package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func filesTestAuth(t *testing.T) {
	old := serverSecret
	serverSecret = []byte("isolated file route test signing key")
	t.Cleanup(func() { serverSecret = old })
}
func filesRequest(h http.Handler, method, path string, auth bool, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if auth {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: signToken(time.Now().Add(time.Hour).Unix())})
	}
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestFilesAuthenticationAndHeaders(t *testing.T) {
	filesTestAuth(t)
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		for _, key := range []string{"Cookie", "Authorization", "Proxy-Authorization", "Forwarded", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-For"} {
			if r.Header.Get(key) != "" {
				t.Errorf("upstream received %s", key)
			}
		}
		if r.Host != r.URL.Host && !strings.HasPrefix(r.Host, "127.0.0.1:") {
			t.Error("wrong Host")
		}
		if r.Header.Get("Origin") != "http://"+r.Host {
			t.Error("Origin was not rewritten")
		}
		if r.URL.Path != "/raw" || r.URL.RawQuery != "path=%2Ffixture.mp4" {
			t.Error("wrong upstream URL")
		}
		if r.Header.Get("Range") != "bytes=2-5" {
			t.Error("range lost")
		}
		w.Header().Set("Content-Range", "bytes 2-5/10")
		w.WriteHeader(206)
		if r.Method != "HEAD" {
			fmt.Fprint(w, "2345")
		}
	}))
	defer upstream.Close()
	h, err := filesProxy(true, strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/files", "/files/", "/files/view?path=x", "/files/raw?path=x", "/files/other", "/files/%2e%2e/raw?path=x", "/files/raw?path=%252Fetc%252Fpasswd"} {
		for _, method := range []string{"GET", "HEAD", "POST", "OPTIONS"} {
			if w := filesRequest(h, method, path, false, map[string]string{"Range": "bytes=0-1"}); w.Code != 401 {
				t.Errorf("%s %s: got %d", method, path, w.Code)
			}
		}
	}
	if calls != 0 {
		t.Fatal("unauthenticated request reached upstream")
	}
	headers := map[string]string{"Authorization": "test-only", "Proxy-Authorization": "test-only", "Origin": "http://example.com", "Range": "bytes=2-5", "Forwarded": "test", "X-Forwarded-For": "test", "X-Forwarded-Host": "test", "X-Forwarded-Proto": "test"}
	for _, method := range []string{"GET", "HEAD"} {
		w := filesRequest(h, method, "/files/raw?path=%2Ffixture.mp4", true, headers)
		if w.Code != 206 || w.Header().Get("Content-Range") != "bytes 2-5/10" {
			t.Errorf("range response: %d", w.Code)
		}
		if method == "GET" && w.Body.String() != "2345" {
			t.Error("range body changed")
		}
	}
	headers["Origin"] = "https://evil.example"
	if w := filesRequest(h, "GET", "/files/raw", true, headers); w.Code != 403 {
		t.Error("cross origin accepted")
	}
	if calls != 2 {
		t.Errorf("upstream calls: %d", calls)
	}
}
func TestFilesOffDownAndAddress(t *testing.T) {
	filesTestAuth(t)
	h, _ := filesProxy(false, "")
	for _, path := range []string{"/files", "/files/", "/files/raw"} {
		if w := filesRequest(h, "GET", path, true, nil); w.Code != 404 {
			t.Error("off route not 404")
		}
	}
	for _, address := range []string{"localhost:8790", "0.0.0.0:8790", "[::1]:8790", "127.0.0.1:http", "127.0.0.1:0", "127.0.0.1:65536"} {
		if _, err := filesProxy(true, address); err == nil {
			t.Errorf("address accepted: %s", address)
		}
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	h, _ = filesProxy(true, strings.TrimPrefix(closed.URL, "http://"))
	w := filesRequest(h, "GET", "/files/", true, nil)
	if w.Code != 502 || w.Body.String() != "File viewer is unavailable\n" {
		t.Error("missing plain 502")
	}
}

// Opt in with the companion checkout to test its real descriptor-based path policy.
func TestFilesViewerPolicy(t *testing.T) {
	viewer := os.Getenv("HFV_TEST_VIEWER")
	if viewer == "" {
		t.Skip("set HFV_TEST_VIEWER to companion viewer.py for integration test")
	}
	filesTestAuth(t)
	root := t.TempDir()
	doc := filepath.Join(root, "hello.md")
	os.WriteFile(doc, []byte("# Hello"), 0600)
	for _, ext := range []string{"mp4", "webm"} {
		os.WriteFile(filepath.Join(root, "clip."+ext), []byte("0123456789"), 0600)
	}
	script := `import sys,threading
sys.path.insert(0,sys.argv[1])
from viewer import Handler,Policy,ThreadingHTTPServer
s=ThreadingHTTPServer(('127.0.0.1',0),Handler);s.policy=Policy([sys.argv[2]],'http://example.com/files')
open(sys.argv[3],'w').write(str(s.server_port))
s.serve_forever()`
	portFile := filepath.Join(root, "port")
	cmd := exec.Command("python3", "-c", script, filepath.Dir(viewer), root, portFile)
	var logs bytes.Buffer
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	var port []byte
	for i := 0; i < 100; i++ {
		port, _ = os.ReadFile(portFile)
		if len(port) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(port) == 0 {
		t.Fatalf("viewer startup failed: %s", logs.String())
	}
	h, err := filesProxy(true, "127.0.0.1:"+string(port))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/etc/passwd", root + "/../hello.md", root + "-other/hello.md", root + "/myToken.md"} {
		w := filesRequest(h, "GET", "/files/raw?path="+url.QueryEscape(name), true, nil)
		if w.Code != 403 {
			t.Errorf("forbidden path returned %d", w.Code)
		}
	}
	for _, ext := range []string{"mp4", "webm"} {
		for _, span := range []string{"2-5", "7-", "-3"} {
			w := filesRequest(h, "GET", "/files/raw?path="+url.QueryEscape(filepath.Join(root, "clip."+ext)), true, map[string]string{"Range": "bytes=" + span, "Origin": "http://example.com"})
			if w.Code != 206 || w.Header().Get("Content-Range") == "" {
				t.Errorf("%s range failed: %d", ext, w.Code)
			}
		}
	}
	w := filesRequest(h, "GET", "/files/view?path="+url.QueryEscape(doc), true, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Hello") {
		t.Error("Markdown not proxied")
	}
	t.Setenv("HERD_REMOTE_FILES", "1")
	t.Setenv("HERD_REMOTE_FILES_ROOTS", `["`+root+`"]`)
	t.Setenv("WSL_DISTRO_NAME", "TestDistro")
	odd := filepath.Join(root, "a b & O'Brien, report.md")
	os.WriteFile(odd, []byte("# Synthetic"), 0600)
	os.Symlink(doc, filepath.Join(root, "link.md"))
	os.Link(doc, filepath.Join(root, "hard.md"))
	os.WriteFile(filepath.Join(root, "secret.md"), []byte("synthetic"), 0600)
	launches := 0
	launch := func(_ context.Context, _ string, _ ...string) error { launches++; return nil }
	for _, name := range []string{root + "/../outside.md", root + "-other/a.md", root + "/link.md", root + "/hard.md", root + "/secret.md", root + "/missing.md", root + "/x;touch sentinel.md"} {
		rec := httptest.NewRecorder()
		openViewerFolder(rec, desktopFixture("POST", "/files/open-folder?path="+url.QueryEscape(name)), "127.0.0.1:"+string(port), launch)
		if rec.Code != 403 {
			t.Errorf("open folder accepted %q: %d", name, rec.Code)
		}
	}
	if launches != 0 {
		t.Fatal("forbidden file launched Explorer")
	}
	{
		rec := httptest.NewRecorder()
		openViewerFolder(rec, desktopFixture("POST", "/files/open-folder?path="+url.QueryEscape(odd)), "127.0.0.1:"+string(port), launch)
		if rec.Code != 200 || launches != 1 {
			t.Errorf("odd filename: %d, launches %d", rec.Code, launches)
		}
	}

}

func TestFilesAuthenticationBeforeMuxCleaning(t *testing.T) {
	filesTestAuth(t)
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer upstream.Close()
	files, err := filesProxy(true, strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/files/", files)
	handler := routeFiles(mux, files)
	for _, path := range []string{"/files/../raw", "/files//raw", "/files/%2e%2e/raw", "/files/%2fraw", "/files/raw"} {
		if w := filesRequest(handler, "GET", path, false, nil); w.Code != 401 {
			t.Errorf("unauthenticated malformed file route returned %d", w.Code)
		}
	}
	if calls != 0 {
		t.Fatal("unauthenticated request reached viewer")
	}
}
