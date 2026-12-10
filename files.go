package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The upstream is deliberately IPv4 loopback, matching the viewer's bind and Host policy.
func filesProxy(enabled bool, address string) (http.Handler, error) {
	if !enabled {
		return http.NotFoundHandler(), nil
	}
	host, port, err := net.SplitHostPort(address)
	number, portErr := strconv.Atoi(port)
	if err != nil || host != "127.0.0.1" || portErr != nil || number < 1 || number > 65535 {
		return nil, fmt.Errorf("HERD_REMOTE_FILES_ADDR must be 127.0.0.1:port")
	}
	upstream := &url.URL{Scheme: "http", Host: address}
	proxy := &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			desktop := desktopRequest(r)
			r.Header.Del("X-Herd-Desktop")
			if desktop {
				r.Header.Set("X-Herd-Desktop", "1")
			}
			r.URL.Scheme, r.URL.Host = upstream.Scheme, upstream.Host
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/files")
			r.URL.RawPath = ""
			r.Host = upstream.Host
			for _, key := range []string{"Cookie", "Authorization", "Proxy-Authorization", "Forwarded", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				r.Header.Del(key)
			}
			// A nil entry suppresses ReverseProxy's automatic X-Forwarded-For.
			r.Header["X-Forwarded-For"] = nil
			if r.Header.Get("Origin") != "" {
				r.Header.Set("Origin", upstream.String())
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Del("Set-Cookie")
			return addViewerToolbar(r, r.Request.Header.Get("X-Herd-Desktop") == "1")
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "File viewer is unavailable", http.StatusBadGateway)
		},
	}
	return requireAuth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/files/open-folder" {
			openViewerFolder(w, r, address, launchExplorer)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "GET or HEAD only", http.StatusMethodNotAllowed)
			return
		}
		// Validate the browser's origin before translating it to the loopback origin.
		// Never trust forwarded headers from the untrusted request.
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != scheme+"://"+r.Host {
			http.Error(w, "Cross-origin reads are blocked", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/files" {
			http.Redirect(w, r, "/files/", http.StatusTemporaryRedirect)
			return
		}
		proxy.ServeHTTP(w, r)
	}), nil
}

func filesRoots() ([]string, error) {
	roots := []string{}
	if os.Getenv("HERD_REMOTE_FILES") != "1" {
		return roots, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	roots = []string{filepath.Join(home, ".claude", "herd-briefs"), filepath.Join(home, "herd-file-viewer", "demo")}
	if value := os.Getenv("HERD_REMOTE_FILES_ROOTS"); value != "" {
		if err := json.Unmarshal([]byte(value), &roots); err != nil {
			return nil, fmt.Errorf("HERD_REMOTE_FILES_ROOTS must be a JSON array: %w", err)
		}
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
			return nil, fmt.Errorf("file roots must be clean absolute folders below /")
		}
	}
	return roots, nil
}

func handleFilesConfig(w http.ResponseWriter, r *http.Request) {
	if !methodGuard(w, r, http.MethodGet) {
		return
	}
	roots, err := filesRoots()
	if err != nil {
		apiError(w, 500, "invalid file roots")
		return
	}
	writeJSON(w, 200, map[string]any{"roots": roots})
}

// Dispatch before ServeMux canonicalizes dot segments or repeated slashes, so
// malformed file requests also pass authentication before any redirect.
func routeFiles(next http.Handler, files http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/files" || strings.HasPrefix(r.URL.Path, "/files/") {
			files.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
