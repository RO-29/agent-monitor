package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDetectLoginKinds(t *testing.T) {
	wr := "https://dash.cloudflare.com/oauth2/auth?response_type=code&client_id=54d11594-84e4-41aa-b438-e81b8fa78ee7&redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Foauth%2Fcallback&scope=account%3Aread&state=abcDEF123&code_challenge=xyz"
	wrapped := wr[:80] + "\n" + wr[80:160] + "\n" + wr[160:]
	cases := []struct {
		name, screen, kind, code string
		port                     int
		enter                    bool
	}{
		{"wrangler wrapped", "$ wrangler login\nAttempting to login via OAuth...\nOpening a link in your default browser: " + wrapped + "\n", "callback", "", 8976, false},
		{"wrangler in claude", "⎿  Opening a link in your default browser: " + wr + "\n\n❯ \n", "callback", "", 8976, false},
		{"gh device", "! First copy your one-time code: 1A2B-3C4D\nPress Enter to open https://github.com/login/device in your browser...", "device", "1A2B-3C4D", 0, true},
		{"atlas", "To verify your account, copy your one-time verification code:\nWXYZ-1234\n\nPaste the code in the browser when prompted to activate your Atlas CLI. Your code will expire after 10 minutes.\n\nTo continue, go to https://account.mongodb.com/account/connect\n", "device", "WXYZ-1234", 0, false},
		{"az", "To sign in, use a web browser to open the page https://microsoft.com/devicelogin and enter the code F8ZK4NQ2L to authenticate.", "device", "F8ZK4NQ2L", 0, false},
		{"sudo", "$ sudo ls\n[sudo] password for rohit: ", "password", "", 0, false},
		{"ssh", "Enter passphrase for key '/Users/x/.ssh/id_ed25519': ", "password", "", 0, false},
		{"paste", "Browser didn't open? Use the url below to sign in:\n\nhttps://claude.ai/oauth/authorize?code=true&client_id=9d1c&response_type=code&redirect_uri=https%3A%2F%2Fconsole.anthropic.com%2Foauth%2Fcode%2Fcallback\n\nPaste code here if prompted >", "paste", "", 0, false},
		{"done", "Opening a link in your default browser: " + wr + "\nSuccessfully logged in.\n$ ", "", "", 0, false},
		{"prose url", "See https://developers.cloudflare.com/workers/ for docs.\n❯ ", "", "", 0, false},
		{"password not last", "Password:\nok\n$ ", "", "", 0, false},
		{"code word on a plain page", "When you mention a task use https://app.clickup.com/t/abc123 (exit code 20250219A)\n", "", "", 0, false},
	}
	for _, c := range cases {
		f := detectLogin(c.screen)
		if c.kind == "" {
			if f != nil {
				t.Errorf("%s: got %+v, want nothing", c.name, f)
			}
			continue
		}
		if f == nil || f.Kind != c.kind || f.Code != c.code || f.Port != c.port || f.NeedEnter != c.enter {
			t.Errorf("%s: got %+v, want kind %s code %q port %d enter %v", c.name, f, c.kind, c.code, c.port, c.enter)
			continue
		}
		if c.kind == "callback" && f.URL != wr {
			t.Errorf("%s: url not joined:\n%s", c.name, f.URL)
		}
	}
}

func TestRelayCallbackOnlyToTheFlowPort(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RequestURI()
		fmt.Fprint(w, "<html><body><h1>You are logged in</h1><script>x()</script></body></html>")
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	var p int
	fmt.Sscan(port, &p)
	f := &LoginFlow{Kind: "callback", Port: p}
	code, txt, err := relayCallback(f, "http://localhost:"+port+"/oauth/callback?code=abc&state=s1")
	if err != nil || code != 200 || got != "/oauth/callback?code=abc&state=s1" || txt != "You are logged in" {
		t.Fatalf("relay = %d %q %v, server saw %q", code, txt, err, got)
	}
	for _, bad := range []string{"http://localhost:1/x", "http://example.com:" + port + "/x", "https://localhost:" + port + "/x", "file:///etc/passwd"} {
		if _, _, err := relayCallback(f, bad); err == nil {
			t.Errorf("relay accepted %s", bad)
		}
	}
}

func TestLoginStoreDismissKeepsItClosed(t *testing.T) {
	prev := logins
	logins = &loginStore{flows: map[string]*LoginFlow{}, dismissed: map[string]time.Time{}, runs: map[string]*loginRun{}}
	t.Cleanup(func() { logins = prev })
	screen := "[sudo] password for rohit: "
	logins.observe("%9", LoginFlow{}, screen)
	l := logins.list()
	if len(l) != 1 || l[0].Kind != "password" {
		t.Fatalf("list = %+v", l)
	}
	logins.dismiss(l[0].ID)
	logins.observe("%9", LoginFlow{}, screen)
	if l := logins.list(); len(l) != 0 {
		t.Fatalf("a dismissed card came back: %+v", l)
	}
	logins.observe("%8", LoginFlow{}, screen)
	if logins.prune(map[string]bool{}) == false || len(logins.list()) != 0 {
		t.Fatal("a gone pane kept its card")
	}
}

func TestRunInteractivePasswordRoundTrip(t *testing.T) {
	if exec.Command("tmux", "-V").Run() != nil {
		t.Skip("no tmux")
	}
	run, err := startRun(`printf 'Password: '; read -rs x; echo; echo "got $x"`, t.TempDir(), "test", "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var f *LoginFlow
	for i := 0; i < 100 && f == nil; i++ {
		time.Sleep(100 * time.Millisecond)
		for _, l := range logins.list() {
			if l.RunID == run.ID && l.Kind == "password" {
				f = &l
			}
		}
	}
	if f == nil {
		t.Fatalf("no password card; flows %+v", logins.list())
	}
	if err := typeSecret(logins.byID(f.ID).target, "hunter2"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("the run did not end")
	}
	if run.exit != 0 || !strings.Contains(run.output, "got hunter2") || strings.Contains(run.output, "Password: hunter2") {
		t.Fatalf("exit %d output %q", run.exit, run.output)
	}
}

func TestTaskOutputSignInOpensACard(t *testing.T) {
	prevL, prevG := logins, taskOutputGlob
	logins = &loginStore{flows: map[string]*LoginFlow{}, dismissed: map[string]time.Time{}, runs: map[string]*loginRun{}}
	root := t.TempDir()
	taskOutputGlob = func() string { return filepath.Join(root, "*", "*", "tasks", "*.output") }
	t.Cleanup(func() { logins, taskOutputGlob = prevL, prevG })
	dir := filepath.Join(root, "-Users-x", "sess-1", "tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "a1.output"), []byte("Opening https://dash.cloudflare.com/oauth2/auth?response_type=code&client_id=c&redirect_uri=http%3A%2F%2Flocalhost%3A1%2Fcb\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b2.output"), []byte(`{"type":"user","text":"https://dash.cloudflare.com/oauth2/auth?client_id=c&redirect_uri=http%3A%2F%2Flocalhost%3A2%2Fcb"}`+"\n"), 0o644)
	out := filepath.Join(dir, "b1.output")
	_ = os.WriteFile(out, []byte("Opening a link in your default browser: https://dash.cloudflare.com/oauth2/auth?response_type=code&client_id=c&redirect_uri=http%3A%2F%2Flocalhost%3A8976%2Foauth%2Fcallback&state=s\n"), 0o644)
	live := map[string]bool{}
	scanTaskOutputs(live, time.Now())
	l := logins.list()
	if len(l) != 1 || l[0].Kind != "callback" || l[0].Port != 8976 || !live["file:"+out] {
		t.Fatalf("list = %+v live %v", l, live)
	}
	_ = os.Remove(out)
	live = map[string]bool{}
	scanTaskOutputs(live, time.Now())
	logins.prune(live)
	if len(logins.list()) != 0 {
		t.Fatal("the card outlived its command")
	}
}
