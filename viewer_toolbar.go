package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const explorerPath = "/mnt/c/Windows/explorer.exe"

// Windows cannot represent these Linux names. Do not hand them to Explorer.
func windowsPath(name, distro string) string {
	if !filepath.IsAbs(name) || filepath.Clean(name) != name || strings.ContainsAny(name, `\<>:"|?*`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return ""
	}
	for _, part := range strings.Split(name, "/")[1:] {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return ""
		}
	}
	if strings.HasPrefix(name, "/mnt/") && len(name) > 7 && name[5] >= 'a' && name[5] <= 'z' && name[6] == '/' {
		return strings.ToUpper(name[5:6]) + ":\\" + strings.ReplaceAll(name[7:], "/", "\\")
	}
	if distro == "" || strings.ContainsAny(distro, `\/<>:"|?*`) || strings.IndexFunc(distro, unicode.IsControl) >= 0 {
		return ""
	}
	return `\\wsl.localhost\` + distro + strings.ReplaceAll(name, "/", "\\")
}

// WSL's LAN hop can hide the peer address. Only a loopback URL qualifies.
// Forwarded headers never grant desktop access.
func desktopRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(peer)
	localHost := host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
	if !localHost || ip == nil || !ip.IsLoopback() {
		return false
	}
	for _, key := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host"} {
		if r.Header.Get(key) != "" {
			return false
		}
	}
	return true
}

func explorerAvailable() bool {
	info, err := os.Stat(explorerPath)
	return err == nil && !info.IsDir() && os.Getenv("WSL_DISTRO_NAME") != ""
}

func viewerName(r *http.Request) string {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 1 || len(q["path"]) != 1 {
		return ""
	}
	return q.Get("path")
}

// Only augment a successful Markdown view from the existing sanitizing viewer.
func addViewerToolbar(response *http.Response, desktop bool) error {
	name := viewerName(response.Request)
	ext := strings.ToLower(filepath.Ext(name))
	if response.Request.Method == http.MethodHead || response.StatusCode != 200 || response.Request.URL.Path != "/view" || (ext != ".md" && ext != ".markdown") || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024+1))
	response.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > 8*1024*1024 {
		return fmt.Errorf("viewer page too large")
	}
	script, err := webFS.ReadFile("web/viewer-toolbar.js")
	if err != nil {
		return err
	}
	win := windowsPath(name, os.Getenv("WSL_DISTRO_NAME"))
	toolbar := `<section id="viewer-tools" aria-label="Document actions" data-path="` + html.EscapeString(name) + `" data-windows="` + html.EscapeString(win) + `"><div class="viewer-buttons"><button type="button" data-copy="markdown" disabled>Copy Markdown</button><button type="button" data-copy="slack" disabled>Copy for Slack</button><button type="button" data-copy="selection">Copy selection as Markdown</button>`
	if win != "" {
		toolbar += `<button type="button" data-copy="windows">Copy Windows path</button>`
		if desktop && explorerAvailable() {
			toolbar += `<button type="button" id="viewer-explorer">Open folder in Explorer</button>`
		}
	}
	toolbar += `</div>`
	if win != "" {
		toolbar += `<div>Windows: <code>` + html.EscapeString(win) + `</code></div>`
	}
	toolbar += `<p id="viewer-copy-status" role="status" aria-live="polite"></p></section>`
	style := `<style>#viewer-tools{margin:16px 0;padding:12px;background:#1d2733;font-size:14px;overflow-wrap:anywhere}.viewer-buttons{display:flex;flex-wrap:wrap;gap:8px}#viewer-tools button{font:inherit;color:inherit;background:#29394b;border:1px solid #6a829b;border-radius:5px;padding:9px 12px;cursor:pointer}#viewer-tools button:disabled{opacity:.5;cursor:wait}#viewer-copy-status{margin:8px 0 0}#viewer-copy-manual{width:100%;min-height:140px;box-sizing:border-box}</style>`
	body = bytes.Replace(body, []byte("<main>"), []byte(style+toolbar+"<main>"), 1)
	body = bytes.Replace(body, []byte("</html>"), append(append([]byte("<script>"), script...), []byte("</script></html>")...), 1)
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	response.Header.Set("Content-Length", fmt.Sprint(len(body)))
	hash := sha256.Sum256(script)
	response.Header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'; media-src 'self'; connect-src 'self'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(hash[:])+"'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox allow-same-origin allow-scripts")
	return nil
}

// The upstream's descriptor walk remains the authority for every allowed file.
// This endpoint never opens file contents or accepts a command or executable.
func openViewerFolder(w http.ResponseWriter, r *http.Request, address string, launch func(context.Context, string, ...string) error) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		apiError(w, 405, "POST only")
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if !desktopRequest(r) || r.Header.Get("Origin") != scheme+"://"+r.Host || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		apiError(w, 403, "Open Explorer from a loopback URL on the server desktop")
		return
	}
	name := viewerName(r)
	win := windowsPath(name, os.Getenv("WSL_DISTRO_NAME"))
	roots, err := filesRoots()
	allowed := false
	for _, root := range roots {
		if strings.HasPrefix(name, root+"/") {
			allowed = true
		}
	}
	if err != nil || !allowed || win == "" {
		apiError(w, 403, "File is not allowed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://"+address+"/raw?path="+url.QueryEscape(name), nil)
	if err != nil {
		apiError(w, 403, "File is not allowed")
		return
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		apiError(w, 502, "File viewer is unavailable")
		return
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		apiError(w, 403, "File is not allowed")
		return
	}
	if err := launch(ctx, explorerPath, "/select,", win); err != nil {
		apiError(w, 502, "Windows Explorer did not open")
		return
	}
	writeJSON(w, 200, map[string]bool{"opened": true})
}

func launchExplorer(ctx context.Context, name string, args ...string) error {
	// Explorer often returns 1 after handing the request to an existing window.
	err := exec.CommandContext(ctx, name, args...).Run()
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 && ctx.Err() == nil {
		return nil
	}
	return err
}
