package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type subqPermitOptions struct {
	dir, quotaGroup string
	cap             int
}

func (o subqPermitOptions) validate(provider string, multiBackend bool) error {
	if o == (subqPermitOptions{}) {
		return nil
	}
	if provider != "subq" || multiBackend {
		return errors.New("shared HTTP permits require a plain --provider=subq run")
	}
	if o.dir == "" || o.cap <= 0 {
		return errors.New("--subq-shared-slot-dir and a positive --subq-shared-cap are required together")
	}
	return nil
}

type subqPermits struct {
	root   *os.Root
	groups []string
	cap    int
}

type subqPermitWaitKey struct{}

func privateSubQPermitDir(dir string) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", errors.New("cannot resolve SubQ shared slot directory")
	}
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", errors.New("SubQ shared slot directory must already exist and be accessible")
	}
	return absolute, nil
}

func subqServiceScope(base string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || !oneOf(u.Scheme, "http", "https") || u.Hostname() == "" ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid SubQ service URL for shared HTTP permits")
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid SubQ service port for shared HTTP permits")
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.Itoa(n)) + u.EscapedPath(), nil
}

func openSubQPermits(ctx context.Context, o subqPermitOptions, base, key string) (*subqPermits, error) {
	if o.dir == "" {
		return nil, nil
	}
	scope, err := subqServiceScope(base)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(o.dir)
	if err != nil {
		return nil, errors.New("SubQ shared slot directory must already exist and be accessible")
	}
	p := &subqPermits{root: root, cap: o.cap}
	if err := p.initialize(ctx, scope, key, o.quotaGroup); err != nil {
		root.Close()
		return nil, err
	}
	return p, nil
}

func (p *subqPermits) initialize(ctx context.Context, scope, key, quotaGroup string) error {
	info, err := p.root.Stat(".")
	if err != nil || info.Mode().Perm() != 0700 {
		return errors.New("SubQ shared slot directory must have mode 0700")
	}
	group := func(kind, secret string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "agentos-subq-permits-v1\x00%s\x00%s", kind, scope)
		return fmt.Sprintf("%x", mac.Sum(nil))
	}
	p.groups = []string{group("credential", key)}
	if quotaGroup != "" {
		p.groups = append(p.groups, group("quota", quotaGroup))
	}
	// Serialize configuration across groups so a rejected cap does not
	// register a cap for another group in the same run.
	config, err := p.openFile("config.lock", os.O_CREATE)
	if err != nil {
		return err
	}
	defer config.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		locked, err := trySubQFileLock(config)
		if err != nil {
			return err
		}
		if locked {
			break
		}
		if err := waitSubQPermit(ctx, subqPermitPoll); err != nil {
			return err
		}
	}
	capacity := strconv.Itoa(p.cap)
	var unset []string
	for _, id := range p.groups {
		marker := id + ".cap"
		existing, err := p.root.Readlink(marker)
		if errors.Is(err, os.ErrNotExist) {
			unset = append(unset, marker)
			continue
		}
		if err != nil {
			return errors.New("cannot read SubQ shared permit cap")
		}
		if existing != capacity {
			return errors.New("incompatible SubQ shared permit cap")
		}
	}
	for _, id := range p.groups {
		for slot := 0; slot < p.cap; slot++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			f, err := p.openSlot(id, slot, os.O_CREATE)
			if err != nil {
				return err
			}
			f.Close()
		}
	}
	for _, marker := range unset {
		// A symlink stores the cap atomically even if the creator dies.
		// It is read as data and never followed.
		if err := p.root.Symlink(capacity, marker); err != nil {
			return errors.New("cannot register SubQ shared permit cap")
		}
	}
	return nil
}

func (p *subqPermits) openSlot(group string, slot, flags int) (*os.File, error) {
	return p.openFile(group+"."+strconv.Itoa(slot), flags)
}

func (p *subqPermits) openFile(name string, flags int) (*os.File, error) {
	f, err := p.root.OpenFile(name, flags|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, errors.New("cannot open SubQ shared permit slot")
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("invalid SubQ shared permit slot")
	}
	return f, nil
}

func (p *subqPermits) tryGroup(group string) (*os.File, error) {
	for slot := 0; slot < p.cap; slot++ {
		f, err := p.openSlot(group, slot, 0)
		if err != nil {
			return nil, err
		}
		locked, err := trySubQFileLock(f)
		if locked {
			return f, nil
		}
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func trySubQFileLock(f *os.File) (bool, error) {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		case !errors.Is(err, syscall.EINTR):
			return false, fmt.Errorf("cannot lock SubQ shared permit file: %w", err)
		}
	}
}

const subqPermitPoll = 20 * time.Millisecond

func waitSubQPermit(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *subqPermits) acquire(ctx context.Context, start func(*httpPacer) (time.Duration, error)) (func(), time.Duration, error) {
	var held [2]*os.File
	release := func() {
		for i, f := range held {
			if f != nil {
				f.Close()
				held[i] = nil
			}
		}
	}
	pacer, _ := ctx.Value(httpPacerKey{}).(*httpPacer)
	var resume func()
	defer func() {
		if resume != nil {
			resume()
		}
	}()
	var pacingSince time.Time
	reportedQueue := false
	for ctx.Err() == nil {
		var available bool
		for i, group := range p.groups {
			f, err := p.tryGroup(group)
			if err != nil {
				release()
				return nil, 0, err
			}
			held[i] = f
			available = f != nil
			if !available {
				break
			}
		}
		delay := subqPermitPoll
		if available && ctx.Err() == nil {
			// Charge the local RPM limiter only once all shared permits are
			// available. Never hold a permit during a pacing delay.
			if start == nil {
				_, delay = pacer.admit()
			} else {
				var err error
				delay, err = start(pacer)
				if err != nil {
					release()
					return nil, 0, err
				}
			}
			if delay == 0 {
				if !pacingSince.IsZero() {
					return release, time.Since(pacingSince), nil
				}
				return release, 0, nil
			}
			if pacingSince.IsZero() {
				pacingSince = time.Now()
			}
		}
		release()
		if resume == nil {
			resume = pauseLaneWatchdog(ctx)
		}
		if !available && !reportedQueue {
			reportedQueue = true
			if notify, ok := ctx.Value(subqPermitWaitKey{}).(func() error); ok {
				if err := notify(); err != nil {
					return nil, 0, err
				}
			}
		}
		if err := waitSubQPermit(ctx, delay); err != nil {
			return nil, 0, err
		}
	}
	return nil, 0, ctx.Err()
}
