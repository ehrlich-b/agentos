package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const searchTimeout = 30 * time.Second
const searchOutputLimit = 32 << 10

type searchResult struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

// Search never returns a verdict and never writes the submitted file to the world.
func (n *leanNode) search(parent context.Context, req checkRequest) (searchResult, error) {
	var result searchResult
	if !validDecl.MatchString(req.Decl) {
		return result, fmt.Errorf("invalid declaration name")
	}
	a, b, err := proofRegion(req.Text, req.Decl)
	if err != nil {
		return result, err
	}
	if b != len(req.Text) {
		return result, fmt.Errorf("text must end after target declaration")
	}
	sig := strings.Index(req.Text[a:b], ":=")
	if sig < 0 {
		return result, fmt.Errorf("missing proof")
	}
	proof := req.Text[a+sig+2 : b]
	if err = filterProof(proof); err != nil {
		return result, err
	}
	if !strings.Contains(proof, "exact?") && !strings.Contains(proof, "apply?") {
		return result, fmt.Errorf("proof must contain exact? or apply?")
	}
	ctx := context.WithValue(parent, leanOutputLimitKey{}, searchOutputLimit)
	slot := n.takeSlot(ctx)
	if slot == 0 {
		return result, ctx.Err()
	}
	defer n.releaseSlot(slot)
	if worker := n.warmSlot(slot); worker != nil {
		worker.stop()
	}
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	if err = os.MkdirAll(n.work, 0700); err != nil {
		return result, err
	}
	work, err := os.MkdirTemp(n.work, "search-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(work)
	file := filepath.Join(work, "Search.lean")
	if err = os.WriteFile(file, []byte(req.Text), 0600); err != nil {
		return result, err
	}
	output, stderr, code, err := n.run(ctx, work, file)
	if err != nil {
		return result, err
	}
	output += stderr
	if len(output) > searchOutputLimit {
		output = output[:searchOutputLimit]
		for !utf8.ValidString(output) {
			output = output[:len(output)-1]
		}
	}
	result.Output, result.ExitCode = output, code
	return result, nil
}

func (r *runState) search(parent context.Context, text, decl string) (searchResult, error) {
	var result searchResult
	ctx, done := r.leanContext(parent)
	defer done()
	raw, _ := json.Marshal(checkRequest{Text: text, Decl: decl})
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(r.opts.leanURL, "/")+"/search", bytes.NewReader(raw))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-AgentOS-Secret", r.nodeSecret)
	client := r.opts.nodeHTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := r.doNodeRequest(client, req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, nodeHTTPError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, searchOutputLimit*6+4096)).Decode(&result)
	return result, err
}
