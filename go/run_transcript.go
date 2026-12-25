package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

type runTranscript struct {
	file   *os.File
	buffer bytes.Buffer
	member *gzip.Writer
}

func openRunTranscript(name string) (*runTranscript, error) {
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	// Keep the transcript locked from inspection through the last append.
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		err = repairRunTranscript(file)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return &runTranscript{file: file}, nil
}

func repairRunTranscript(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular transcript file")
	}
	reader := bufio.NewReader(file)
	var verified int64
	for verified < info.Size() {
		// gzip reports a short header as unexpected EOF even if its bytes
		// do not match the gzip magic number and deflate method.
		header, err := reader.Peek(3)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if !bytes.HasPrefix([]byte{0x1f, 0x8b, 8}, header) {
			return fmt.Errorf("verify transcript member at byte %d: %w", verified, gzip.ErrHeader)
		}
		err = verifyTranscriptMember(reader)
		if errors.Is(err, io.ErrUnexpectedEOF) {
			length := info.Size() - verified
			if err := checkForLaterTranscriptMember(file, verified, length); err != nil {
				return err
			}
			if err := archiveTranscriptTail(file, verified, length); err != nil {
				return fmt.Errorf("preserve damaged transcript tail: %w", err)
			}
			return file.Truncate(verified)
		}
		if err != nil {
			return fmt.Errorf("verify transcript member at byte %d: %w", verified, err)
		}
		position, err := file.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		verified = position - int64(reader.Buffered())
	}
	return nil
}

func verifyTranscriptMember(reader *bufio.Reader) error {
	member, err := gzip.NewReader(reader)
	if err != nil {
		return err
	}
	defer member.Close()
	member.Multistream(false)
	_, err = io.Copy(io.Discard, member)
	return err
}

// A truncated stream can consume bytes from a later member before reporting
// EOF. Refuse to trim if the suspect tail contains another verified member.
func checkForLaterTranscriptMember(file *os.File, start, length int64) error {
	offset := start + 1
	end := start + length
	reader := bufio.NewReader(io.NewSectionReader(file, offset, end-offset))
	for {
		part, err := reader.ReadSlice(0x1f)
		offset += int64(len(part))
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err != nil:
			return err
		}
		suffix, err := reader.Peek(2)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if bytes.Equal(suffix, []byte{0x8b, 8}) {
			candidate := bufio.NewReader(io.NewSectionReader(file, offset-1, end-offset+1))
			if verifyTranscriptMember(candidate) == nil {
				return fmt.Errorf("damaged transcript contains a later gzip member at byte %d", offset-1)
			}
		}
	}
}

func archiveTranscriptTail(file *os.File, offset, length int64) error {
	dir := file.Name() + ".damaged"
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	tail, err := os.CreateTemp(dir, ".tail-*")
	if err != nil {
		return err
	}
	defer os.Remove(tail.Name())
	n, err := io.Copy(tail, io.NewSectionReader(file, offset, length))
	if err == nil && n != length {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = tail.Sync()
	}
	if closeErr := tail.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	name := filepath.Join(dir, filepath.Base(tail.Name())[1:]+".gz")
	// Publish only a complete copy and never overwrite earlier evidence.
	if err := os.Link(tail.Name(), name); err != nil {
		return err
	}
	for _, dir := range []string{dir, filepath.Dir(dir)} {
		handle, err := os.Open(dir)
		if err != nil {
			return err
		}
		err = handle.Sync()
		if closeErr := handle.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *runTranscript) write(value any) error {
	t.buffer.Reset()
	if t.member == nil {
		t.member = gzip.NewWriter(&t.buffer)
	} else {
		t.member.Reset(&t.buffer)
	}
	err := json.NewEncoder(t.member).Encode(value)
	if closeErr := t.member.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	_, err = t.file.Write(t.buffer.Bytes())
	return err
}
