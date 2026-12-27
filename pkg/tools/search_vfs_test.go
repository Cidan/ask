//go:build !windows

package tools

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestGrepWithRg_LongLineNoDeadlock(t *testing.T) {
	dir := t.TempDir()
	fakeRg := filepath.Join(dir, "fake-rg")
	// Emits a single >5 MiB matching line followed by a normal line. With
	// bufio.Scanner's 4 MiB token limit, reading would fail with ErrTooLong
	// while the child blocks on a full pipe buffer.
	script := `#!/bin/sh
printf '/tmp/bundle.js\0001:LONG_HIT_'
head -c 5242880 /dev/zero | tr '\0' 'a'
printf '\n/tmp/bundle.js\0002:SECOND_HIT\n'
`
	if err := os.WriteFile(fakeRg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, errText := GrepRun(ctx, fakeRg, GrepSearch{Pattern: "HIT"}, dir)
	if errText != "" {
		t.Fatalf("grepWithRg failed: %s", errText)
	}
	if !strings.Contains(out, "Line 1: LONG_HIT_") {
		t.Errorf("missing truncated long-line match in output:\n%s", out)
	}
	if !strings.Contains(out, "Line 2: SECOND_HIT") {
		t.Errorf("missing second match after long line in output:\n%s", out)
	}
}

func TestGrepWithGo_SkipsFIFOAndLargeSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	writeTestFile(t, root, "ok.go", "package ok\nconst Needle = \"found\"\n")

	fifo := filepath.Join(root, "blocked.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	bigTarget := filepath.Join(outside, "huge.txt")
	big := strings.Repeat("x", 2<<20) + "\nNeedle in huge symlink target\n"
	if err := os.WriteFile(bigTarget, []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bigTarget, filepath.Join(root, "link-huge.txt")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, errText := GrepRun(ctx, "", GrepSearch{Pattern: "Needle"}, root)
	if errText != "" {
		t.Fatalf("grepWithGo failed: %s", errText)
	}
	if !strings.Contains(out, "ok.go") || !strings.Contains(out, "const Needle") {
		t.Errorf("missing expected match in ok.go:\n%s", out)
	}
	if strings.Contains(out, "link-huge.txt") {
		t.Errorf("walked symlink must be skipped, got:\n%s", out)
	}
}

type fakeSearchReq struct {
	fieldNum    int
	workspaceID string
	prefixes    []string
	pattern     string
	literal     bool
	context     uint32
	includes    []string
	maxMatches  uint32
}

func startFakeVFSDaemon(t *testing.T, searchFieldNum int, mountPoint string, handler func(fakeSearchReq) []byte) string {
	t.Helper()
	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "control.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				body, err := readVFSFrame(c)
				if err != nil {
					return
				}
				num, typ, n := protowire.ConsumeTag(body)
				if n < 0 || typ != protowire.BytesType {
					return
				}
				payload, m := protowire.ConsumeBytes(body[n:])
				if m < 0 {
					return
				}
				if num == 10 {
					var ws []byte
					ws = protowire.AppendTag(ws, 1, protowire.BytesType)
					ws = protowire.AppendString(ws, "ws-1")
					ws = protowire.AppendTag(ws, 2, protowire.BytesType)
					ws = protowire.AppendString(ws, mountPoint)
					ws = protowire.AppendTag(ws, 5, protowire.VarintType)
					ws = protowire.AppendVarint(ws, 1)

					var sr []byte
					sr = protowire.AppendTag(sr, 4, protowire.BytesType)
					sr = protowire.AppendBytes(sr, ws)

					var resp []byte
					resp = protowire.AppendTag(resp, 7, protowire.BytesType)
					resp = protowire.AppendBytes(resp, sr)
					_ = writeVFSFrame(c, resp)
					return
				}
				if int(num) == searchFieldNum {
					req := decodeFakeSearchReq(int(num), payload)
					frames := handler(req)
					_, _ = c.Write(frames)
				}
			}(conn)
		}
	}()
	return sockPath
}

func decodeFakeSearchReq(fieldNum int, b []byte) fakeSearchReq {
	req := fakeSearchReq{fieldNum: fieldNum}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			break
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			req.workspaceID = v
			b = b[m:]
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			req.prefixes = append(req.prefixes, v)
			b = b[m:]
		case num == 4 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			req.pattern = v
			b = b[m:]
		case num == 5 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			req.literal = v != 0
			b = b[m:]
		case num == 9 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			req.context = uint32(v)
			b = b[m:]
		case num == 10 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			req.includes = append(req.includes, v)
			b = b[m:]
		case num == 12 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			req.maxMatches = uint32(v)
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			b = b[m:]
		}
	}
	return req
}

func encodeFrame(body []byte) []byte {
	var out []byte
	var buf strings.Builder
	_ = writeVFSFrame(&buf, body)
	out = []byte(buf.String())
	return out
}

func encodeSearchEventResp(ev []byte) []byte {
	var resp []byte
	resp = protowire.AppendTag(resp, 13, protowire.BytesType)
	resp = protowire.AppendBytes(resp, ev)
	return encodeFrame(resp)
}

func TestGrepWithVFS_ControlSocketAndFallback(t *testing.T) {
	mountDir := t.TempDir()
	subDir := filepath.Join(mountDir, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, mountDir, "pkg/sub/local.go", "package sub\nconst FallbackHit = true\n")

	var mu sync.Mutex
	var lastReq fakeSearchReq
	mode := "match"

	sockPath := startFakeVFSDaemon(t, 17, mountDir, func(req fakeSearchReq) []byte {
		mu.Lock()
		lastReq = req
		curMode := mode
		mu.Unlock()

		switch curMode {
		case "match":
			var ln1 []byte
			ln1 = protowire.AppendTag(ln1, 1, protowire.VarintType)
			ln1 = protowire.AppendVarint(ln1, 4)
			ln1 = protowire.AppendTag(ln1, 2, protowire.BytesType)
			ln1 = protowire.AppendString(ln1, "// context before")
			ln1 = protowire.AppendTag(ln1, 3, protowire.VarintType)
			ln1 = protowire.AppendVarint(ln1, 1)

			var ln2 []byte
			ln2 = protowire.AppendTag(ln2, 1, protowire.VarintType)
			ln2 = protowire.AppendVarint(ln2, 5)
			ln2 = protowire.AppendTag(ln2, 2, protowire.BytesType)
			ln2 = protowire.AppendString(ln2, "func IndexedHit() {}")

			var ev1 []byte
			ev1 = protowire.AppendTag(ev1, 1, protowire.BytesType)
			ev1 = protowire.AppendString(ev1, "pkg/sub/indexed.go")
			ev1 = protowire.AppendTag(ev1, 2, protowire.BytesType)
			ev1 = protowire.AppendBytes(ev1, ln1)
			ev1 = protowire.AppendTag(ev1, 2, protowire.BytesType)
			ev1 = protowire.AppendBytes(ev1, ln2)

			var doneEv []byte
			doneEv = protowire.AppendTag(doneEv, 4, protowire.VarintType)
			doneEv = protowire.AppendVarint(doneEv, 1)

			return append(encodeSearchEventResp(ev1), encodeSearchEventResp(doneEv)...)

		case "fallback":
			var fb []byte
			fb = protowire.AppendTag(fb, 4, protowire.VarintType)
			fb = protowire.AppendVarint(fb, 1)
			fb = protowire.AppendTag(fb, 6, protowire.VarintType)
			fb = protowire.AppendVarint(fb, 1)
			return encodeSearchEventResp(fb)

		case "refused":
			var resp []byte
			resp = protowire.AppendTag(resp, 1, protowire.BytesType)
			resp = protowire.AppendString(resp, "invalid regex: unclosed group")
			resp = protowire.AppendTag(resp, 11, protowire.VarintType)
			resp = protowire.AppendVarint(resp, 1)
			return encodeFrame(resp)
		}
		return nil
	})

	orig := vfsControlSocketsFn
	vfsControlSocketsFn = func() []vfsDaemonSocket {
		return []vfsDaemonSocket{{path: sockPath, searchFieldNum: 17}}
	}
	t.Cleanup(func() { vfsControlSocketsFn = orig })

	// 1. Subdirectory search hits the VFS daemon and expands brace include globs.
	out, errText := GrepRun(context.Background(), "", GrepSearch{
		Pattern:     "IndexedHit",
		LiteralText: true,
		Context:     1,
		Include:     "*.{go,rs}",
	}, subDir)
	if errText != "" {
		t.Fatalf("vfs grep failed: %s", errText)
	}
	wantPath := filepath.Join(mountDir, "pkg", "sub", "indexed.go")
	if !strings.Contains(out, wantPath) || !strings.Contains(out, "Line 4- // context before") || !strings.Contains(out, "Line 5: func IndexedHit() {}") {
		t.Errorf("unexpected VFS grep output:\n%s", out)
	}
	mu.Lock()
	got := lastReq
	mu.Unlock()
	if got.workspaceID != "ws-1" || len(got.prefixes) != 1 || got.prefixes[0] != "pkg/sub" {
		t.Errorf("unexpected workspace/prefixes: %+v", got)
	}
	if !got.literal || got.context != 1 || len(got.includes) != 2 || got.includes[0] != "*.go" || got.includes[1] != "*.rs" {
		t.Errorf("unexpected query fields: %+v", got)
	}

	// 2. fallback_needed falls back cleanly to local grepWithGo.
	mu.Lock()
	mode = "fallback"
	mu.Unlock()
	out, errText = GrepRun(context.Background(), "", GrepSearch{Pattern: "FallbackHit"}, subDir)
	if errText != "" {
		t.Fatalf("fallback grep failed: %s", errText)
	}
	if !strings.Contains(out, "local.go") || !strings.Contains(out, "const FallbackHit = true") {
		t.Errorf("expected local fallback hit, got:\n%s", out)
	}

	// 3. Refused error (invalid regex) surfaces directly without falling back.
	mu.Lock()
	mode = "refused"
	mu.Unlock()
	if _, errText = GrepRun(context.Background(), "", GrepSearch{Pattern: "("}, subDir); !strings.Contains(errText, "invalid regex") {
		t.Errorf("expected refused error, got %q", errText)
	}
}
