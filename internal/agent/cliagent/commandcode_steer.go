package cliagent

import (
	"bufio"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// commandCodeSteerSource is Crush's Command Code mod (see the file).
//
//go:embed commandcode_steer.mjs
var commandCodeSteerSource []byte

// commandCodeSteerEnv names the socket the mod connects to.
const commandCodeSteerEnv = "CRUSH_COMMANDCODE_STEER"

// commandCodeSteer hands messages queued mid-turn to a running Command Code
// turn through Crush's mod. Command Code's ACP server refuses a second
// session/prompt while one runs; its agent loop takes queued steering
// messages after each tool call, or before it would stop, and the mod
// reports each one it took.
type commandCodeSteer struct {
	dir     string
	ln      net.Listener
	ready   atomic.Bool
	done    chan struct{} // closed when serve returns
	serving bool          // serve was started

	mu   sync.Mutex
	conn net.Conn
	n    int
	open map[int]string // sent to the mod, not taken in yet
}

// newCommandCodeSteer listens for the mod and returns the arguments and
// environment that load it. A nil result (with no error worth failing the
// turn) leaves the turn without mid-turn messages, as before.
func newCommandCodeSteer() (*commandCodeSteer, []string, []string) {
	mod, err := commandCodeSteerMod()
	if err != nil {
		slog.Warn("Writing the Command Code steering mod", "error", err)
		return nil, nil, nil
	}
	dir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "crush-cc-")
	if err != nil {
		slog.Warn("Making the Command Code steering socket", "error", err)
		return nil, nil, nil
	}
	sock := filepath.Join(dir, "steer.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		slog.Warn("Listening for the Command Code steering mod", "error", err)
		return nil, nil, nil
	}
	s := &commandCodeSteer{dir: dir, ln: ln, open: map[int]string{}, done: make(chan struct{})}
	return s, []string{"--mod", mod}, []string{commandCodeSteerEnv + "=" + sock}
}

// commandCodeSteerMod writes the mod to Crush's cache, named by its content
// so an updated Crush never loads an old copy.
func commandCodeSteerMod() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "crush", "commandcode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256(commandCodeSteerSource)
	path := filepath.Join(dir, "crush-steer-"+hex.EncodeToString(sum[:8])+".mjs")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	tmp, err := os.CreateTemp(dir, "crush-steer-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(commandCodeSteerSource); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

// start serves the mod in the background; see serve.
func (s *commandCodeSteer) start(taken func(text string)) {
	s.serving = true
	go s.serve(taken)
}

// serve accepts the mod's connection and calls taken with the text of each
// message the turn takes in, until the connection or listener closes.
func (s *commandCodeSteer) serve(taken func(text string)) {
	defer close(s.done)
	conn, err := s.ln.Accept()
	if err != nil {
		return
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	lines := bufio.NewScanner(conn)
	lines.Buffer(make([]byte, 0, 4096), 1<<20)
	for lines.Scan() {
		var msg struct {
			Ready bool `json:"ready"`
			Taken *int `json:"taken"`
		}
		if json.Unmarshal(lines.Bytes(), &msg) != nil {
			continue
		}
		if msg.Ready {
			s.ready.Store(true)
		}
		if msg.Taken == nil {
			continue
		}
		s.mu.Lock()
		text, ok := s.open[*msg.Taken]
		delete(s.open, *msg.Taken)
		s.mu.Unlock()
		if ok {
			taken(text)
		}
	}
	s.ready.Store(false)
}

// send hands prompt to the mod; text is what Crush queued, reported back
// once taken. It reports whether the mod got it.
func (s *commandCodeSteer) send(text, prompt string) bool {
	if !s.ready.Load() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return false
	}
	s.n++
	line, err := json.Marshal(map[string]any{"id": s.n, "text": prompt})
	if err != nil {
		return false
	}
	if _, err := s.conn.Write(append(line, '\n')); err != nil {
		return false
	}
	s.open[s.n] = text
	return true
}

// close stops listening and waits for serve, so no message is reported
// after the turn ends.
func (s *commandCodeSteer) close() {
	_ = s.ln.Close()
	s.mu.Lock()
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.mu.Unlock()
	if s.serving {
		<-s.done
	}
	_ = os.RemoveAll(s.dir)
}
