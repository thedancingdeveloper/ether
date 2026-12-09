// Command ether-plan-probe runs Ether's stream planner on one NZB and prints
// the facts of the stream Ether would serve for it: the inner file name,
// container, plan kind and exact byte size, plus a hash of the first 64 KiB.
//
//	ether-plan-probe --providers providers.yaml --nzb release.nzb.gz
//
// It uses stream.Engine.OpenForProbe, the planner Engine.Open uses, so the
// size it reports is the byte length Ether streams. It runs no ffprobe and
// reads only the articles the planner needs (plus the head, with
// --head-hash).
//
// Exit status: 0 with one JSON object on stdout, also for releases that can
// never be streamed (kind "encrypted" or "unplayable"); 1 for transient
// errors (network, timeout, missing articles) worth retrying; 2 for bad
// input (flags, provider file, NZB).
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"go.yaml.in/yaml/v3"
)

// FactsVersion changes when the meaning of a field changes.
const FactsVersion = 1

// headBytes is how much of the stream head_sha256 covers.
const headBytes = 64 << 10

// maxNZBBytes bounds the (decompressed) NZB read from input.
const maxNZBBytes = 256 << 20

// Set at build time: -X main.plannerRev=<sha12> -X main.etherVersion=0.3.33.
var (
	plannerRev   = ""
	etherVersion = "0.3.33"
)

const (
	exitOK        = 0
	exitTransient = 1
	exitBadInput  = 2
)

// Facts is the JSON object printed on stdout.
type Facts struct {
	FactsVersion int    `json:"facts_version"`
	Planner      string `json:"planner"`
	Kind         string `json:"kind"`
	InnerName    string `json:"inner_name"`
	Container    string `json:"container"`
	Size         int64  `json:"size"`
	Video        bool   `json:"video"`
	HeadSHA256   string `json:"head_sha256,omitempty"`
	ArticlesRead int64  `json:"articles_read"`
	Reason       string `json:"reason,omitempty"`
}

type badInputError struct{ err error }

func (e badInputError) Error() string { return e.err.Error() }
func (e badInputError) Unwrap() error { return e.err }

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ether-plan-probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nzbPath := fs.String("nzb", "-", "NZB file (plain or gzip), - for stdin")
	providersPath := fs.String("providers", "", "Usenet provider list (JSON or YAML)")
	timeout := fs.Duration("timeout", 60*time.Second, "bound on the whole probe")
	headHash := fs.Bool("head-hash", true, "hash the first 64 KiB of the stream")
	rev := fs.String("planner-rev", "", "planner revision to report (default: build revision)")
	if err := fs.Parse(args); err != nil {
		return exitBadInput
	}
	if *providersPath == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "ether-plan-probe: --providers is required and no positional arguments are taken")
		return exitBadInput
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "ether-plan-probe: --timeout must be positive")
		return exitBadInput
	}
	providers, err := loadProviders(*providersPath)
	if err != nil {
		fmt.Fprintf(stderr, "ether-plan-probe: providers: %v\n", err)
		return exitBadInput
	}
	data, err := readNZB(*nzbPath, stdin)
	if err != nil {
		fmt.Fprintf(stderr, "ether-plan-probe: nzb: %v\n", err)
		return exitBadInput
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	fetcher := usenet.New(providers, usenet.Options{Logger: discardLogger(), MinIdle: -1, KeepAlive: -1})
	defer func() { _ = fetcher.Close() }()
	facts, err := probe(ctx, fetcher, data, probeOptions{HeadHash: *headHash, Planner: plannerName(*rev)})
	if err != nil {
		fmt.Fprintf(stderr, "ether-plan-probe: %v\n", err)
		var bad badInputError
		if errors.As(err, &bad) {
			return exitBadInput
		}
		return exitTransient
	}
	if err := json.NewEncoder(stdout).Encode(facts); err != nil {
		fmt.Fprintf(stderr, "ether-plan-probe: write: %v\n", err)
		return exitTransient
	}
	return exitOK
}

type probeOptions struct {
	HeadHash bool
	Planner  string
}

// probe opens data with a fresh engine over fetcher and returns its facts.
// A release that can never be streamed gives facts, not an error.
func probe(ctx context.Context, fetcher core.ArticleFetcher, data []byte, o probeOptions) (Facts, error) {
	eng := stream.New(fetcher, nil, stream.Options{HotBufferBytes: 16 << 20, Retries: 1}, discardLogger())
	defer func() { _ = eng.Close() }()
	facts := Facts{FactsVersion: FactsVersion, Planner: o.Planner}
	src, err := eng.OpenForProbe(ctx, "plan-probe", data)
	if err != nil {
		if errors.Is(err, stream.ErrInvalidNZB) {
			return Facts{}, badInputError{err}
		}
		if ctx.Err() != nil {
			return Facts{}, fmt.Errorf("probe timed out: %w", err)
		}
		kind := stream.ClassifyProbeError(err)
		if kind == "" {
			return Facts{}, err
		}
		facts.Kind, facts.Reason = kind, reason(err)
		facts.ArticlesRead = eng.Stats().Fetches
		return facts, nil
	}
	defer func() { _ = src.Close() }()
	pf, ok := stream.ProbeFacts(src)
	if !ok {
		return Facts{}, fmt.Errorf("probe: unexpected source type %T", src)
	}
	facts.Kind, facts.InnerName, facts.Container, facts.Video = pf.Kind, pf.Name, pf.Container, pf.Video
	if !pf.Video {
		facts.Reason = "no playable video"
		facts.ArticlesRead = eng.Stats().Fetches
		return facts, nil
	}
	facts.Size = pf.Size
	if o.HeadHash && pf.Size > 0 {
		buf := make([]byte, min(int64(headBytes), pf.Size))
		n, err := readFull(ctx, src, buf)
		if err != nil {
			return Facts{}, fmt.Errorf("reading head: %w", err)
		}
		sum := sha256.Sum256(buf[:n])
		facts.HeadSHA256 = hex.EncodeToString(sum[:])
	}
	facts.ArticlesRead = eng.Stats().Fetches
	return facts, nil
}

type contextReaderAt interface {
	ReadAtContext(ctx context.Context, p []byte, off int64) (int, error)
}

func readFull(ctx context.Context, src core.MediaSource, buf []byte) (int, error) {
	if r, ok := src.(contextReaderAt); ok {
		n, err := r.ReadAtContext(ctx, buf, 0)
		if err == io.EOF && n == len(buf) {
			err = nil
		}
		return n, err
	}
	n, err := src.ReadAt(buf, 0)
	if err == io.EOF && n == len(buf) {
		err = nil
	}
	return n, err
}

// reason is a short, credential-free label for an unplayable verdict.
func reason(err error) string {
	for _, c := range []struct {
		err   error
		label string
	}{
		{stream.ErrEncrypted, "encrypted"},
		{stream.ErrCompressed, "compressed archive"},
		{stream.ErrSolid, "solid archive"},
		{stream.ErrNoPlayableFile, "no playable file"},
		{stream.ErrUnsupported, "unsupported archive"},
		{stream.ErrCorrupt, "corrupt"},
		{stream.ErrIncomplete, "incomplete"},
		{core.ErrNotAvailable, "non-video archive"},
	} {
		if errors.Is(err, c.err) {
			return c.label
		}
	}
	return "rejected"
}

func plannerName(rev string) string {
	if rev == "" {
		rev = plannerRev
	}
	if rev == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" {
					rev = s.Value
				}
			}
		}
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if rev == "" {
		rev = "unknown"
	}
	return "ether-" + etherVersion + "-" + rev
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// readNZB reads path (or r for "-"), gunzipping it when it starts with the
// gzip magic bytes.
func readNZB(path string, r io.Reader) ([]byte, error) {
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	data, err := readLimited(r)
	if err != nil {
		return nil, err
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		defer zr.Close()
		if data, err = readLimited(zr); err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("empty input")
	}
	return data, nil
}

func readLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxNZBBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxNZBBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxNZBBytes)
	}
	return data, nil
}

// loadProviders reads a provider list in Ether's config format, as JSON or
// YAML: a list, {"providers": [...]}, or {"usenet": {"providers": [...]}}.
// A provider without an "enabled" key is enabled. Errors never quote the
// file's contents, so they cannot leak a password.
func loadProviders(path string) ([]config.UsenetProvider, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("not valid JSON or YAML")
	}
	list, err := providerList(doc)
	if err != nil {
		return nil, err
	}
	var out []config.UsenetProvider
	for i, item := range list {
		b, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("provider %d: unsupported value", i)
		}
		p := config.UsenetProvider{Enabled: true}
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, fmt.Errorf("provider %d: wrong field type", i)
		}
		if p.ID == "" {
			p.ID = fmt.Sprintf("provider-%d", i+1)
		}
		if p.Host == "" || p.Port <= 0 {
			return nil, fmt.Errorf("provider %s: host and port are required", p.ID)
		}
		if p.Connections <= 0 {
			p.Connections = 4
		}
		out = append(out, p)
	}
	enabled := 0
	for _, p := range out {
		if p.Enabled {
			enabled++
		}
	}
	if enabled == 0 {
		return nil, errors.New("no enabled provider")
	}
	return out, nil
}

func providerList(doc any) ([]any, error) {
	switch v := doc.(type) {
	case []any:
		return v, nil
	case map[string]any:
		for _, k := range []string{"providers", "usenet"} {
			sub, ok := v[k]
			if !ok {
				continue
			}
			if k == "usenet" {
				return providerList(sub)
			}
			if list, ok := sub.([]any); ok {
				return list, nil
			}
		}
	}
	return nil, errors.New(`expected a provider list, {"providers": [...]} or {"usenet": {"providers": [...]}}`)
}
