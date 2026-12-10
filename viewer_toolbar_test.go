package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWindowsPaths(t *testing.T) {
	for _, tc := range []struct{ name, distro, want string }{
		{"/home/user/a b & O'Brien, report.md", "Debian", `\\wsl.localhost\Debian\home\user\a b & O'Brien, report.md`},
		{"/mnt/c/Users/A/report.md", "Debian", `C:\Users\A\report.md`},
		{"/mnt/d/reports/a.md", "Debian", `D:\reports\a.md`},
		{"/home/user/a.md", "", ""}, {"/home/user/a.md", "../Ubuntu", ""},
		{"/home/user/../a.md", "Ubuntu", ""}, {"/home/user/a\n.md", "Ubuntu", ""},
		{`/home/user/a".md`, "Ubuntu", ""}, {"/home/user/a /report.md", "Ubuntu", ""},
	} {
		if got := windowsPath(tc.name, tc.distro); got != tc.want {
			t.Errorf("%q: %q != %q", tc.name, got, tc.want)
		}
	}
}

func desktopFixture(method, path string) *http.Request {
	r := httptest.NewRequest(method, "http://localhost:18787"+path, nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("Origin", "http://localhost:18787")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}
func TestDesktopRequest(t *testing.T) {
	for _, tc := range []struct {
		host, peer, forwarded string
		want                  bool
	}{
		{"localhost:18787", "127.0.0.1:123", "", true}, {"127.0.0.1:18787", "127.0.0.1:123", "", true},
		{"[::1]:18787", "[::1]:123", "", true}, {"10.10.69.99:8787", "127.0.0.1:123", "", false},
		{"localhost:18787", "10.0.0.9:123", "", false}, {"localhost:18787", "127.0.0.1:123", "10.0.0.9", false},
	} {
		r := desktopFixture("POST", "/files/open-folder")
		r.Host = tc.host
		r.RemoteAddr = tc.peer
		r.Header.Set("X-Forwarded-For", tc.forwarded)
		if got := desktopRequest(r); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

func TestOpenFolderRestrictions(t *testing.T) {
	t.Setenv("HERD_REMOTE_FILES", "1")
	t.Setenv("HERD_REMOTE_FILES_ROOTS", `["/allowed"]`)
	t.Setenv("WSL_DISTRO_NAME", "Debian")
	upstreamCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		if r.Method != "HEAD" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unsafe validation request")
		}
		if r.URL.Query().Get("path") != "/allowed/a b & O'Brien, report.md" {
			w.WriteHeader(403)
		}
	}))
	defer upstream.Close()
	calls := 0
	launch := func(_ context.Context, exe string, args ...string) error {
		calls++
		if exe != explorerPath || !reflect.DeepEqual(args, []string{"/select,", `\\wsl.localhost\Debian\allowed\a b & O'Brien, report.md`}) {
			t.Errorf("unexpected arguments: %s %q", exe, args)
		}
		return nil
	}
	address := strings.TrimPrefix(upstream.URL, "http://")
	for _, name := range []string{"/etc/passwd", "/allowed-other/a.md", "/allowed/../a.md", "/allowed/a\n.md", `/allowed/a".md`, "/allowed/missing.md", "/allowed/symlink.md", "/allowed/myToken.md"} {
		w := httptest.NewRecorder()
		openViewerFolder(w, desktopFixture("POST", "/files/open-folder?path="+url.QueryEscape(name)), address, launch)
		if w.Code != 403 {
			t.Errorf("%q: %d", name, w.Code)
		}
	}
	good := "/files/open-folder?path=" + url.QueryEscape("/allowed/a b & O'Brien, report.md")
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Method = "GET" }, func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }, func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") },
		func(r *http.Request) { r.Host = "10.0.0.2:18787" }, func(r *http.Request) { r.Header.Set("Forwarded", "for=127.0.0.1") },
	} {
		r := desktopFixture("POST", good)
		mutate(r)
		w := httptest.NewRecorder()
		before := upstreamCalls
		openViewerFolder(w, r, address, launch)
		if w.Code != 403 && w.Code != 405 {
			t.Errorf("bad request: %d", w.Code)
		}
		if upstreamCalls != before {
			t.Error("rejected request reached viewer")
		}
	}
	if calls != 0 {
		t.Fatal("rejected request launched Explorer")
	}
	{
		w := httptest.NewRecorder()
		openViewerFolder(w, desktopFixture("POST", good), address, launch)
		if w.Code != 200 || calls != 1 {
			t.Errorf("valid file: %d, calls %d", w.Code, calls)
		}
	}
	filesTestAuth(t)
	h, _ := filesProxy(true, address)
	w := filesRequest(h, "POST", good, false, nil)
	if w.Code != 401 {
		t.Error("Explorer endpoint bypassed authentication")
	}
}

func TestToolbarInjection(t *testing.T) {
	t.Setenv("WSL_DISTRO_NAME", "TestDistro")
	for _, tc := range []struct {
		path, method string
		status       int
		toolbar      bool
	}{
		{"/view?path=/allowed/report.md", "GET", 200, true}, {"/view?path=/allowed/a.markdown", "GET", 200, true},
		{"/raw?path=/allowed/report.md", "GET", 200, false}, {"/view?path=/allowed/report.md", "HEAD", 200, false},
		{"/view?path=/allowed/clip.mp4", "GET", 200, false}, {"/view?path=/allowed/report.md", "GET", 403, false},
	} {
		r := httptest.NewRequest(tc.method, "http://127.0.0.1:8790"+tc.path, nil)
		response := &http.Response{StatusCode: tc.status, Request: r, Header: http.Header{"Content-Type": []string{"text/html"}}, Body: io.NopCloser(strings.NewReader("<html><header>Linux path</header><main><h1>Hi</h1></main></html>"))}
		if err := addViewerToolbar(response, false); err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		if strings.Contains(string(body), `id="viewer-tools"`) != tc.toolbar {
			t.Errorf("%s: wrong injection", tc.path)
		}
		if tc.toolbar {
			if !strings.Contains(string(body), `\\wsl.localhost\TestDistro\allowed\`) || strings.Contains(string(body), `id="viewer-explorer"`) {
				t.Error("wrong Windows toolbar")
			}
			if !strings.Contains(response.Header.Get("Content-Security-Policy"), "script-src 'sha256-") || !strings.Contains(response.Header.Get("Content-Security-Policy"), "connect-src 'self'") {
				t.Error("missing fixed script policy")
			}
			if fmt.Sprint(len(body)) != response.Header.Get("Content-Length") {
				t.Error("incorrect length")
			}
		}
	}
}

// An opt-in, isolated walkthrough server. It creates only synthetic cookies in
// memory and never runs main's config/password loading or backend watchers.
func TestViewerWalkthrough(t *testing.T) {
	address := os.Getenv("VIEWER_WALKTHROUGH_ADDR")
	if address == "" {
		t.Skip("walkthrough only")
	}
	filesTestAuth(t)
	upstream := os.Getenv("VIEWER_WALKTHROUGH_UPSTREAM")
	files, err := filesProxy(true, upstream)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/files/", files)
	mux.HandleFunc("/test-entry", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: signToken(4102444800), HttpOnly: true, Path: "/", SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/files/view?path="+url.QueryEscape(filepath.Join(os.Getenv("VIEWER_WALKTHROUGH_ROOT"), "sample.md")), http.StatusSeeOther)
	})
	t.Log("Synthetic walkthrough ready")
	if err := http.ListenAndServe(address, mux); err != nil {
		t.Fatal(err)
	}
}

func TestSlackConversion(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for conversion tests")
	}
	out, err := exec.Command(node, "testdata/viewer-toolbar-test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("conversion failed: %s", out)
	}
}

func TestProxyToolbarDesktopBoundary(t *testing.T) {
	filesTestAuth(t)
	t.Setenv("WSL_DISTRO_NAME", "TestDistro")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><main><h1>Hi</h1></main></html>")
	}))
	defer upstream.Close()
	h, err := filesProxy(true, strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"10.10.69.99:8787", "127.0.0.1:18787"} {
		r := desktopFixture("GET", "/files/view?path=/allowed/report.md")
		r.Host = host
		r.Header.Del("Origin")
		r.AddCookie(&http.Cookie{Name: cookieName, Value: signToken(4102444800)})
		r.Header.Set("X-Herd-Desktop", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("proxy failed: %d", w.Code)
		}
		want := host == "127.0.0.1:18787" && explorerAvailable()
		if strings.Contains(w.Body.String(), `id="viewer-explorer"`) != want {
			t.Errorf("%s: wrong Explorer visibility", host)
		}
	}
}
