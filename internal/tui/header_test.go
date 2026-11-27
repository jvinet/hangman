package tui

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/config"
)

// outsiderListener hands the broker's server connections that come from an
// address off its allowlist.
type outsiderListener struct{ net.Listener }

func (l outsiderListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return outsiderConn{c}, err
}

type outsiderConn struct{ net.Conn }

func (outsiderConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(100, 64, 0, 9), Port: 5555}
}

// rejectOutsider sends the engine's HTTP API one request from off its
// allowlist, which raises the header's alert.
func rejectOutsider(t *testing.T, e *broker.Engine) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.toml")
	cfgText := "listen = \"127.0.0.1:0\"\n[[allow]]\nip = \"127.0.0.1\"\nhost = \"dev\"\n" +
		"[execution]\nrun_as = \"\"\n[audit]\ndb = \"" + filepath.Join(dir, "a.db") + "\"\n"
	if err := os.WriteFile(path, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := broker.NewServer(e, cfg)
	go s.Serve(outsiderListener{ln}) //nolint:errcheck // Shutdown ends it
	t.Cleanup(func() { _ = s.Shutdown(t.Context()) })
	resp, err := http.Get("http://" + ln.Addr().String() + "/v1/tools") //nolint:noctx // a test's one request
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an outsider got %d", resp.StatusCode)
	}
}

// The Alert line reaches the operator. tuikit clips the info panel at the
// rows it was told it has, six unless told otherwise, and the Alert line
// is a seventh: from 24a84e7, which added Notify, until this test, no alert
// was ever drawn.
func TestHeaderShowsTheAlert(t *testing.T) {
	a, e, _ := newApp(t)
	rejectOutsider(t, e)
	a.Update(changedMsg{})
	for _, size := range [][2]int{{160, 50}, {120, 30}} {
		w, h := size[0], size[1]
		a.Update(tea.WindowSizeMsg{Width: w, Height: h})
		frame := strings.Split(ansi.Strip(a.View().Content), "\n")
		if len(frame) != h {
			t.Errorf("%dx%d: the frame has %d rows", w, h, len(frame))
		}
		for i, row := range frame {
			if n := ansi.StringWidth(row); n > w {
				t.Errorf("%dx%d: row %d is %d cells wide", w, h, i, n)
			}
		}
		// The alert wraps under its value: the panel is at most infoWidth.
		header := strings.Join(strings.Fields(strings.Join(frame[:9], " ")), " ")
		for _, want := range []string{"Notify: off", "Alert: rejected a connection from 100.64.0.9:5555 (1 rejected)"} {
			if !strings.Contains(header, want) {
				t.Errorf("%dx%d: the header lacks %q:\n%s", w, h, want, strings.Join(frame[:9], "\n"))
			}
		}
		for _, row := range frame[:9] {
			if strings.Contains(row, "rejected)") &&
				!strings.HasPrefix(row, strings.Repeat(" ", 1+infoValueColumn)+"rejected)") {
				t.Errorf("%dx%d: the alert's second row isn't in the value column: %q", w, h, row)
			}
		}
	}
}
