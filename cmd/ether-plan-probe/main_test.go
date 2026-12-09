package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

const segSize = 64_001

func mkv(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e37))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	copy(b, []byte{0x1a, 0x45, 0xdf, 0xa3})
	return b
}

func rarVolumes(t *testing.T, files []archivetest.RARFile, opts archivetest.RAROptions, base string) map[string][]byte {
	t.Helper()
	vols, err := archivetest.BuildRAR(files, opts)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for i, v := range vols {
		name := base + ".rar"
		if len(vols) > 1 {
			name = fmt.Sprintf("%s.part%02d.rar", base, i+1)
		}
		out[name] = v
	}
	return out
}

type fixture struct {
	srv  *nntptest.Server
	nzb  []byte
	post *nntptest.Posting
}

func post(t *testing.T, files map[string][]byte, meta map[string]string) fixture {
	t.Helper()
	srv := nntptest.Start(t, nntptest.Options{})
	p, err := srv.Post(files, segSize, nntptest.PostOptions{Meta: meta})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{srv: srv, nzb: p.NZB, post: p}
}

func (f fixture) fetcher(t *testing.T) *usenet.Fetcher {
	t.Helper()
	fe := usenet.New([]config.UsenetProvider{f.srv.Provider("primary", 4)}, usenet.Options{MinIdle: -1, KeepAlive: -1})
	t.Cleanup(func() { _ = fe.Close() })
	return fe
}

func runProbe(t *testing.T, f fixture) Facts {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	facts, err := probe(ctx, f.fetcher(t), f.nzb, probeOptions{HeadHash: true, Planner: "ether-test"})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	return facts
}

// openLive opens the NZB the way playback does (Engine.Open) on a separate
// engine and fetcher and returns the served name, size and full bytes.
func openLive(t *testing.T, f fixture) (string, int64, []byte) {
	t.Helper()
	eng := stream.New(f.fetcher(t), nil, stream.Options{}, nil)
	t.Cleanup(func() { _ = eng.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	src, err := eng.Open(ctx, "live", f.nzb)
	if err != nil {
		t.Fatalf("Engine.Open: %v", err)
	}
	defer src.Close()
	data, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size()))
	if err != nil {
		t.Fatalf("read live stream: %v", err)
	}
	return src.Name(), src.Size(), data
}

func head(b []byte) string {
	sum := sha256.Sum256(b[:min(len(b), headBytes)])
	return hex.EncodeToString(sum[:])
}

func TestProbeMatchesOpen(t *testing.T) {
	video := mkv(1, 3_000_000)
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		meta  map[string]string
		kind  string
		inner string
	}{
		{
			name:  "direct mkv",
			files: map[string][]byte{"Movie.2019.1080p.mkv": video, "Movie.2019.1080p.nfo": []byte("nfo")},
			kind:  stream.ProbeKindDirect, inner: "Movie.2019.1080p.mkv",
		},
		{
			name: "stored multi-volume rar5",
			files: rarVolumes(t, []archivetest.RARFile{{Name: "Movie.2019.1080p/Movie.2019.1080p.mkv", Data: video}},
				archivetest.RAROptions{Version: 5, VolumeSize: 400_000}, "Movie.2019.1080p"),
			kind: stream.ProbeKindRARStore, inner: "Movie.2019.1080p.mkv",
		},
		{
			name: "stored multi-volume rar4",
			files: rarVolumes(t, []archivetest.RARFile{{Name: "Movie.2019.1080p.mkv", Data: video}},
				archivetest.RAROptions{Version: 4, VolumeSize: 500_000, NewNumbering: true}, "Movie.2019.1080p"),
			kind: stream.ProbeKindRARStore, inner: "Movie.2019.1080p.mkv",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := post(t, tc.files, tc.meta)
			facts := runProbe(t, f)
			name, size, data := openLive(t, f)
			if facts.Size != size || facts.Size != int64(len(video)) {
				t.Fatalf("probe size %d, Engine.Open size %d, video %d", facts.Size, size, len(video))
			}
			if !bytes.Equal(data, video) {
				t.Fatal("live stream bytes differ from the posted video")
			}
			if facts.InnerName != name || facts.InnerName != tc.inner {
				t.Fatalf("inner name %q, Engine.Open name %q, want %q", facts.InnerName, name, tc.inner)
			}
			if facts.Kind != tc.kind || facts.Container != "mkv" || !facts.Video {
				t.Fatalf("facts %+v", facts)
			}
			if facts.HeadSHA256 != head(video) {
				t.Fatalf("head_sha256 %s, want %s", facts.HeadSHA256, head(video))
			}
			if facts.ArticlesRead <= 0 || facts.FactsVersion != 1 || facts.Planner != "ether-test" {
				t.Fatalf("facts %+v", facts)
			}
		})
	}
}

func TestProbeEncryptedWithPasswordMatchesOpen(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "archive", "testdata", "7z-crypto", "content.7z"))
	if err != nil {
		t.Skipf("fixture: %v", err)
	}
	f := post(t, map[string][]byte{"video.7z": raw}, map[string]string{"password": "Secret"})
	facts := runProbe(t, f)
	name, size, data := openLive(t, f)
	if facts.Size != size || facts.InnerName != name || !facts.Video {
		t.Fatalf("facts %+v; Engine.Open %q %d", facts, name, size)
	}
	if facts.HeadSHA256 != head(data) {
		t.Fatal("head_sha256 does not match the decrypted stream")
	}
}

func TestProbeUnplayableFacts(t *testing.T) {
	video := mkv(2, 2_000_000)
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		kind  string
	}{
		{
			name: "encrypted rar without password",
			files: rarVolumes(t, []archivetest.RARFile{{Name: "Movie.mkv", Data: video, Encrypted: true}},
				archivetest.RAROptions{Version: 5, VolumeSize: 400_000}, "Movie"),
			kind: stream.ProbeKindEncrypted,
		},
		{
			name: "compressed rar",
			files: rarVolumes(t, []archivetest.RARFile{{Name: "Movie.mkv", Data: video, Method: 3}},
				archivetest.RAROptions{Version: 5, VolumeSize: 400_000}, "Movie"),
			kind: stream.ProbeKindUnplayable,
		},
		{
			name: "non-video archive",
			files: rarVolumes(t, []archivetest.RARFile{{Name: "Book/Book.pdf", Data: mkv(3, 900_000)[4:]}},
				archivetest.RAROptions{Version: 5, VolumeSize: 400_000}, "Book"),
			kind: stream.ProbeKindUnplayable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := post(t, tc.files, nil)
			facts := runProbe(t, f)
			if facts.Kind != tc.kind || facts.Video || facts.Size != 0 || facts.HeadSHA256 != "" {
				t.Fatalf("facts %+v, want kind %s", facts, tc.kind)
			}
		})
	}
}

func TestProbeMissingArticlesIsTransient(t *testing.T) {
	f := post(t, map[string][]byte{"Movie.mkv": mkv(4, 500_000)}, nil)
	for _, pf := range f.post.Files {
		for _, seg := range pf.Segments {
			f.srv.SetMissing(true, seg.MessageID)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if facts, err := probe(ctx, f.fetcher(t), f.nzb, probeOptions{}); err == nil {
		t.Fatalf("want an error, got %+v", facts)
	}
}

func writeProviders(t *testing.T, srv *nntptest.Server, password string) string {
	t.Helper()
	p := srv.Provider("primary", 2)
	path := filepath.Join(t.TempDir(), "providers.yaml")
	body := fmt.Sprintf("usenet:\n  providers:\n    - id: primary\n      host: %q\n      port: %d\n      username: user\n      password: %q\n      connections: 2\n", p.Host, p.Port, password)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunGzipStdinAndExitCodes(t *testing.T) {
	video := mkv(5, 1_000_000)
	f := post(t, map[string][]byte{"Show.S01E01.mkv": video}, nil)
	const secret = "pw-must-not-leak"
	f.srv.SetCredentials("user", secret)
	providers := writeProviders(t, f.srv, secret)

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(f.nzb)
	_ = zw.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"--providers", providers, "--timeout", "30s", "--planner-rev", "abcdef0123456789"}, &gz, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var facts Facts
	if err := json.Unmarshal(stdout.Bytes(), &facts); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if facts.Size != int64(len(video)) || facts.InnerName != "Show.S01E01.mkv" || facts.Planner != "ether-0.3.33-abcdef012345" {
		t.Fatalf("facts %+v", facts)
	}
	if strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("want one JSON line, got %q", stdout.String())
	}

	// Wrong password: a transient failure, and the password never printed.
	bad := writeProviders(t, f.srv, "wrong-"+secret)
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"--providers", bad, "--timeout", "5s", "--nzb", writeFile(t, f.nzb)}, nil, &stdout, &stderr)
	if code != exitTransient || stdout.Len() != 0 {
		t.Fatalf("exit %d stdout %q", code, stdout.String())
	}
	if strings.Contains(stderr.String(), secret) {
		t.Fatal("stderr leaks the provider password")
	}

	for _, args := range [][]string{
		{"--nzb", writeFile(t, f.nzb)},                                            // no providers
		{"--providers", providers, "--nzb", writeFile(t, []byte("not an nzb"))},   // bad NZB
		{"--providers", writeFile(t, []byte("password: [")), "--nzb", "x.nzb"},    // bad provider file
		{"--providers", providers, "--nzb", filepath.Join(t.TempDir(), "absent")}, // missing file
	} {
		stderr.Reset()
		if code := run(context.Background(), args, nil, io.Discard, &stderr); code != exitBadInput {
			t.Errorf("%v: exit %d (%s)", args, code, stderr.String())
		}
		if strings.Contains(stderr.String(), secret) {
			t.Fatal("stderr leaks the provider password")
		}
	}
}

func writeFile(t *testing.T, b []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadProvidersShapes(t *testing.T) {
	for _, body := range []string{
		`[{"host":"h","port":119}]`,
		`{"providers":[{"host":"h","port":119}]}`,
		"usenet:\n  providers:\n    - host: h\n      port: 119\n",
	} {
		ps, err := loadProviders(writeFile(t, []byte(body)))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if len(ps) != 1 || !ps[0].Enabled || ps[0].Connections != 4 || ps[0].ID == "" {
			t.Fatalf("%s: %+v", body, ps)
		}
	}
	if _, err := loadProviders(writeFile(t, []byte(`[{"host":"h","port":119,"enabled":false}]`))); err == nil {
		t.Fatal("want an error for no enabled provider")
	}
}
