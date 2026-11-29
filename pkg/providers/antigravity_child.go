package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cidan/ask/pkg/herdr"
)

// AntigravityStartArgs is what launching an agy child needs.
type AntigravityStartArgs struct {
	Binary string
	Argv   []string
	Dir    string
	Env    []string
}

// AntigravityProcess is a running `agy` child as ask sees it: stream-json
// events in on stdin, out on stdout, diagnostics on stderr.
type AntigravityProcess interface {
	Stdin() io.WriteCloser
	// Stdout reaches EOF when the child exits.
	Stdout() io.Reader
	Stderr() io.Reader
	// Interrupt ends the running turn the way Ctrl+C does: agy writes an
	// interrupted result, cancels its in-flight MCP call, and exits.
	Interrupt() error
	// Stop closes stdin, kills the child's process group, and waits for it.
	Stop() error
}

// AntigravityStart launches an `agy` child. Swappable in tests, which stand in
// a fake child speaking the same stream-json protocol so a whole session runs
// with no process.
var AntigravityStart = func(args AntigravityStartArgs) (AntigravityProcess, error) {
	cmd := exec.Command(args.Binary, args.Argv...)
	cmd.Dir = args.Dir
	cmd.Env = args.Env
	agySetProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("antigravity: start %s: %w", args.Binary, err)
	}
	return &agyExecProcess{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

type agyExecProcess struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.Reader
	stderr   io.Reader
	stopOnce sync.Once
	stopErr  error
}

func (p *agyExecProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *agyExecProcess) Stdout() io.Reader     { return p.stdout }
func (p *agyExecProcess) Stderr() io.Reader     { return p.stderr }
func (p *agyExecProcess) Interrupt() error      { return agyInterruptProcess(p.cmd.Process) }

func (p *agyExecProcess) Stop() error {
	p.stopOnce.Do(func() {
		_ = p.stdin.Close()
		_ = agyKillProcessGroup(p.cmd.Process)
		p.stopErr = p.cmd.Wait()
	})
	return p.stopErr
}

// agySignInMarker is what agy prints on stderr when it has no usable login
// and is about to open a browser and wait for one.
const agySignInMarker = "Authentication required"

// errAgySignIn is returned when the child cannot run for want of a login.
var errAgySignIn = errors.New("antigravity: agy is not signed in — run `agy` in a terminal once to sign in")

// errAgyExited is returned when the child's stdout closed unexpectedly.
var errAgyExited = errors.New("antigravity: agy exited")

// agyConn is the event-level transport to one agy child.
type agyConn struct {
	proc       AntigravityProcess
	events     chan agEvent
	signIn     chan struct{}
	done       chan struct{}
	stderrDone chan struct{}
	tail       *ringBuffer
	// out queues stdin lines for writeLoop: a child that is not reading its
	// stdin (agy waiting for a login) must not block the model.
	out chan []byte
	// discard drops events nobody will read: an interrupted or replaced
	// child's last frames must not block its reader.
	discard  atomic.Bool
	signOnce sync.Once
}

// agyDial launches a child and returns an event-level conn over its stdio.
func agyDial(args AntigravityStartArgs) (*agyConn, error) {
	proc, err := AntigravityStart(args)
	if err != nil {
		return nil, err
	}
	c := &agyConn{
		proc:       proc,
		events:     make(chan agEvent, 256),
		signIn:     make(chan struct{}),
		done:       make(chan struct{}),
		stderrDone: make(chan struct{}),
		tail:       &ringBuffer{max: 8192},
		out:        make(chan []byte, 64),
	}
	go c.readStdout(proc.Stdout())
	go c.readStderr(proc.Stderr())
	go c.writeLoop(proc.Stdin())
	return c, nil
}

// writeLoop writes queued lines to the child's stdin in order until the child
// exits. A write fails once Stop closes stdin, so a write the child never
// read does not outlive it.
func (c *agyConn) writeLoop(w io.Writer) {
	for {
		select {
		case b := <-c.out:
			_, _ = w.Write(b)
		case <-c.done:
			return
		}
	}
}

func (c *agyConn) readStdout(r io.Reader) {
	defer close(c.done)
	defer close(c.events)
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSpace(line)
			if len(line) > 0 && line[0] == '{' {
				var ev agEvent
				if json.Unmarshal(line, &ev) == nil && ev.Event != "" && !c.discard.Load() {
					c.events <- ev
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *agyConn) readStderr(r io.Reader) {
	defer close(c.stderrDone)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		_, _ = c.tail.Write([]byte(line + "\n"))
		if strings.Contains(line, agySignInMarker) {
			c.signOnce.Do(func() { close(c.signIn) })
		}
	}
}

// send queues v as one NDJSON line for the child's stdin. Safe for concurrent
// use; it never waits on the child reading.
func (c *agyConn) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	select {
	case c.out <- append(b, '\n'):
		return nil
	case <-c.done:
		return errAgyExited
	}
}

func (c *agyConn) writeUser(text string) error {
	return c.send(agUserEvent{Event: "user", Message: agUserMessage{Role: "user", Content: text}})
}

// signalInterrupt asks the child to end its running turn; the events it
// writes from here on are dropped.
func (c *agyConn) signalInterrupt() {
	c.discard.Store(true)
	_ = c.proc.Interrupt()
}

// waitExit waits, bounded by grace, for the child to exit, and stops it
// either way.
func (c *agyConn) waitExit(grace time.Duration) {
	select {
	case <-c.done:
	case <-time.After(grace):
	}
	_ = c.stop()
}

func (c *agyConn) stop() error {
	c.discard.Store(true)
	err := c.proc.Stop()
	// Unblock a reader parked on a full channel so it can see EOF.
	for range c.events {
	}
	return err
}

// agyStderrGrace bounds how long an exit error waits for the rest of the
// child's stderr, which can trail its stdout.
const agyStderrGrace = 500 * time.Millisecond

// stderrTail returns the end of the child's stderr, once it has been read to
// EOF or the grace has passed.
func (c *agyConn) stderrTail() string {
	select {
	case <-c.stderrDone:
	case <-time.After(agyStderrGrace):
	}
	return c.tail.String()
}

// agySessionEnv is the environment of an agy child: ask's own, minus herdr's
// pane variables (a child must not report over ask's status in the pane),
// with agy's own compaction moved to the full window. ask compacts the
// conversation itself, the same way on every provider, and rebuilds the child
// from the result; a child that also compacted would hold a history ask never
// sent.
func agySessionEnv() []string {
	src := herdr.WithoutPaneEnv(os.Environ())
	out := make([]string, 0, len(src)+1)
	for _, kv := range src {
		if strings.HasPrefix(kv, "AGY_CLI_AUTO_COMPACT_OVERRIDE=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "AGY_CLI_AUTO_COMPACT_OVERRIDE=100%")
}

// agyArgv builds the flags for one child: stream-json both ways, the
// generated agent, ask's MCP server pre-approved, slash commands off (a user
// message starting with "/" is text, not an agy command), and a private log.
// A non-empty effort is passed as --effort (see agyEffortFlag); a non-empty
// conversation resumes it instead of starting a new one.
func agyArgv(modelID, effort, logFile, conversation string) []string {
	settings, _ := json.Marshal(map[string]any{
		"permissions": map[string]any{"allow": []string{"mcp(" + agyMCPServerName + "/*)"}},
	})
	argv := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--agent", agyAgentName,
		"--log-file", logFile,
		"--disable-slash-commands",
		"--settings", string(settings),
	}
	if m := strings.TrimSpace(modelID); m != "" {
		argv = append(argv, "--model", m)
	}
	if effort != "" {
		argv = append(argv, "--effort", effort)
	}
	if conversation != "" {
		argv = append(argv, "--conversation", conversation)
	}
	return argv
}

// AntigravityDeleteConversation removes one conversation agy saved for a
// child ask ran: the record (through `agy conversations clean`, which also
// updates agy's index) and the artifact directory agy keeps beside it, which
// clean leaves behind. Only ids ask's own children reported are ever passed,
// so other sessions' conversations — including those of other ask processes
// running at the same time — are untouched. Swappable in tests.
var AntigravityDeleteConversation = func(binary, id string) {
	if !agyConversationID(id) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "conversations", "clean", "--yes", id)
	cmd.Env = agySessionEnv()
	_ = cmd.Run()
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		_ = os.RemoveAll(filepath.Join(home, ".gemini", "antigravity-cli", "brain", id))
	}
}

// agyConversationID reports whether id has the UUID shape agy gives a
// conversation, so nothing else can reach a delete.
func agyConversationID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdef", r) {
				return false
			}
		}
	}
	return true
}
