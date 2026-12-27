package tools

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	vfsDialTimeout = 500 * time.Millisecond
	vfsMaxFrame    = 64 << 20
)

type vfsDaemonSocket struct {
	path           string
	searchFieldNum int
}

var vfsControlSocketsFn = defaultVFSControlSockets

type vfsWorkspace struct {
	id         string
	mountPoint string
	mounted    bool
}

type vfsSearchEvent struct {
	path           string
	lines          []vfsSearchLine
	done           bool
	truncated      bool
	fallbackNeeded bool
}

type vfsSearchLine struct {
	lineNumber uint32
	text       string
	isContext  bool
}

type vfsResponse struct {
	errMsg  string
	refused bool
	status  []vfsWorkspace
	search  *vfsSearchEvent
}

// grepWithVFS queries a local quayfs or okfs daemon over its Unix control
// socket when root lies inside a mounted virtual workspace. It returns
// handled=false on any miss, offline daemon, or fallback signal so the caller
// falls back to rg or grepWithGo transparently.
func grepWithVFS(ctx context.Context, pattern string, s GrepSearch, around int, root string) ([]GrepMatch, string, bool) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, "", false
	}

	cleanRoot := filepath.Clean(root)
	evalRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		evalRoot = ""
	}

	for _, sock := range vfsControlSocketsFn() {
		if sock.path == "" {
			continue
		}
		if _, err := os.Stat(sock.path); err != nil {
			continue
		}
		ws, relPrefix, ok := matchVFSWorkspace(ctx, sock.path, cleanRoot, evalRoot)
		if !ok {
			continue
		}
		matches, errText, handled := runVFSSearch(ctx, sock, ws, relPrefix, pattern, s, around)
		if handled {
			return matches, errText, true
		}
	}
	return nil, "", false
}

func matchVFSWorkspace(ctx context.Context, sockPath, cleanRoot, evalRoot string) (vfsWorkspace, string, bool) {
	conn, err := dialVFSSocket(ctx, sockPath)
	if err != nil {
		return vfsWorkspace{}, "", false
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	// Request{status: Status{}} (field 10, empty message).
	var req []byte
	req = protowire.AppendTag(req, 10, protowire.BytesType)
	req = protowire.AppendBytes(req, nil)
	if err := writeVFSFrame(conn, req); err != nil {
		return vfsWorkspace{}, "", false
	}
	body, err := readVFSFrame(conn)
	if err != nil {
		return vfsWorkspace{}, "", false
	}
	resp, err := decodeVFSResponse(body)
	if err != nil || resp.errMsg != "" {
		return vfsWorkspace{}, "", false
	}

	var best vfsWorkspace
	var bestRel string
	bestLen := -1
	for _, ws := range resp.status {
		if !ws.mounted || ws.mountPoint == "" {
			continue
		}
		mp := filepath.Clean(ws.mountPoint)
		if rel, matched := pathUnderMount(cleanRoot, mp); matched && len(mp) > bestLen {
			best = ws
			best.mountPoint = mp
			bestRel = rel
			bestLen = len(mp)
		} else if evalRoot != "" {
			evalMP, err := filepath.EvalSymlinks(mp)
			if err != nil {
				evalMP = mp
			}
			if rel, matched := pathUnderMount(evalRoot, evalMP); matched && len(evalMP) > bestLen {
				best = ws
				best.mountPoint = mp
				bestRel = rel
				bestLen = len(evalMP)
			}
		}
	}
	if bestLen < 0 {
		return vfsWorkspace{}, "", false
	}
	return best, bestRel, true
}

func pathUnderMount(target, mountPoint string) (string, bool) {
	if target == mountPoint {
		return "", true
	}
	prefix := mountPoint + string(filepath.Separator)
	if strings.HasPrefix(target, prefix) {
		rel := strings.TrimPrefix(target, prefix)
		return strings.Trim(filepath.ToSlash(rel), "/"), true
	}
	return "", false
}

func runVFSSearch(ctx context.Context, sock vfsDaemonSocket, ws vfsWorkspace, relPrefix, pattern string, s GrepSearch, around int) ([]GrepMatch, string, bool) {
	conn, err := dialVFSSocket(ctx, sock.path)
	if err != nil {
		return nil, "", false
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	var searchMsg []byte
	if ws.id != "" {
		searchMsg = protowire.AppendTag(searchMsg, 1, protowire.BytesType)
		searchMsg = protowire.AppendString(searchMsg, ws.id)
	} else {
		searchMsg = protowire.AppendTag(searchMsg, 2, protowire.BytesType)
		searchMsg = protowire.AppendString(searchMsg, ws.mountPoint)
	}
	if relPrefix != "" {
		searchMsg = protowire.AppendTag(searchMsg, 3, protowire.BytesType)
		searchMsg = protowire.AppendString(searchMsg, relPrefix)
	}
	searchMsg = protowire.AppendTag(searchMsg, 4, protowire.BytesType)
	searchMsg = protowire.AppendString(searchMsg, pattern)
	if s.LiteralText {
		searchMsg = protowire.AppendTag(searchMsg, 5, protowire.VarintType)
		searchMsg = protowire.AppendVarint(searchMsg, 1)
	}
	if around > 0 {
		searchMsg = protowire.AppendTag(searchMsg, 9, protowire.VarintType)
		searchMsg = protowire.AppendVarint(searchMsg, uint64(around))
	}
	if s.Include != "" {
		for _, g := range ExpandBraces(s.Include) {
			g = strings.TrimSpace(g)
			if g == "" {
				continue
			}
			if relPrefix != "" && strings.Contains(g, "/") {
				g = relPrefix + "/" + strings.TrimPrefix(g, "/")
			}
			searchMsg = protowire.AppendTag(searchMsg, 10, protowire.BytesType)
			searchMsg = protowire.AppendString(searchMsg, g)
		}
	}
	searchMsg = protowire.AppendTag(searchMsg, 12, protowire.VarintType)
	searchMsg = protowire.AppendVarint(searchMsg, uint64(MaxSearchHits+1))

	var req []byte
	req = protowire.AppendTag(req, protowire.Number(sock.searchFieldNum), protowire.BytesType)
	req = protowire.AppendBytes(req, searchMsg)
	if err := writeVFSFrame(conn, req); err != nil {
		return nil, "", false
	}

	var matches []GrepMatch
	for {
		body, err := readVFSFrame(conn)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, "", false
			}
			if ctx.Err() != nil {
				return nil, ctx.Err().Error(), true
			}
			return nil, "", false
		}
		resp, err := decodeVFSResponse(body)
		if err != nil {
			return nil, "", false
		}
		if resp.errMsg != "" {
			if resp.refused {
				return nil, resp.errMsg, true
			}
			return nil, "", false
		}
		ev := resp.search
		if ev == nil {
			return nil, "", false
		}
		if ev.fallbackNeeded {
			return nil, "", false
		}
		if ev.path != "" {
			fullPath := filepath.Join(ws.mountPoint, filepath.FromSlash(ev.path))
			for _, ln := range ev.lines {
				matches = append(matches, GrepMatch{
					File:    fullPath,
					Line:    int(ln.lineNumber),
					Text:    strings.TrimRight(ln.text, "\r\n"),
					Context: ln.isContext,
				})
			}
		}
		if ev.done {
			return matches, "", true
		}
	}
}

func dialVFSSocket(ctx context.Context, sockPath string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: vfsDialTimeout}
	return dialer.DialContext(ctx, "unix", sockPath)
}

func writeVFSFrame(w io.Writer, body []byte) error {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

func readVFSFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > vfsMaxFrame {
		return nil, errors.New("vfs control frame too large")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

func decodeVFSResponse(b []byte) (vfsResponse, error) {
	var out vfsResponse
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return out, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			out.errMsg = v
			b = b[m:]
		case num == 11 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			out.refused = v != 0
			b = b[m:]
		case num == 7 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			ws, err := decodeVFSStatusReply(v)
			if err != nil {
				return out, err
			}
			out.status = ws
			b = b[m:]
		case num == 13 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			ev, err := decodeVFSSearchEvent(v)
			if err != nil {
				return out, err
			}
			out.search = &ev
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return out, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return out, nil
}

func decodeVFSStatusReply(b []byte) ([]vfsWorkspace, error) {
	var out []vfsWorkspace
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		if num == 4 && typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			ws, err := decodeVFSWorkspace(v)
			if err != nil {
				return nil, err
			}
			out = append(out, ws)
			b = b[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		b = b[m:]
	}
	return out, nil
}

func decodeVFSWorkspace(b []byte) (vfsWorkspace, error) {
	var ws vfsWorkspace
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return ws, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return ws, protowire.ParseError(m)
			}
			ws.id = v
			b = b[m:]
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return ws, protowire.ParseError(m)
			}
			ws.mountPoint = v
			b = b[m:]
		case num == 5 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return ws, protowire.ParseError(m)
			}
			ws.mounted = v != 0
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return ws, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return ws, nil
}

func decodeVFSSearchEvent(b []byte) (vfsSearchEvent, error) {
	var ev vfsSearchEvent
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return ev, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(b)
			if m < 0 {
				return ev, protowire.ParseError(m)
			}
			ev.path = v
			b = b[m:]
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return ev, protowire.ParseError(m)
			}
			ln, err := decodeVFSSearchLine(v)
			if err != nil {
				return ev, err
			}
			ev.lines = append(ev.lines, ln)
			b = b[m:]
		case num == 4 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return ev, protowire.ParseError(m)
			}
			ev.done = v != 0
			b = b[m:]
		case num == 5 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return ev, protowire.ParseError(m)
			}
			ev.truncated = v != 0
			b = b[m:]
		case num == 6 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return ev, protowire.ParseError(m)
			}
			ev.fallbackNeeded = v != 0
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return ev, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return ev, nil
}

func decodeVFSSearchLine(b []byte) (vfsSearchLine, error) {
	var ln vfsSearchLine
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return ln, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return ln, protowire.ParseError(m)
			}
			ln.lineNumber = uint32(v)
			b = b[m:]
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return ln, protowire.ParseError(m)
			}
			ln.text = string(v)
			b = b[m:]
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return ln, protowire.ParseError(m)
			}
			ln.isContext = v != 0
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return ln, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return ln, nil
}
