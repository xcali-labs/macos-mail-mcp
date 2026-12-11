package mail

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const DefaultLinkPort = 8793

var (
	linkServerOnce sync.Once
	uuidRe         = regexp.MustCompile(`\A[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}\z`)
	goPathRe       = regexp.MustCompile(`\A/go/([a-z]+)/([A-Za-z0-9_-]{1,800})\z`)
)

// BounceLink returns an http://127.0.0.1:8793/go/mail/<base64> link that Jan
// Desktop and other markdown clients render as clickable and that redirects the
// browser straight to Apple Mail's message:// URI.
func BounceLink(messageIDHeader string) string {
	id := strings.Trim(strings.TrimSpace(messageIDHeader), "<>")
	if !validMailLinkID(id) {
		return ""
	}
	b64 := base64.RawURLEncoding.EncodeToString([]byte(id))
	return fmt.Sprintf("http://127.0.0.1:%d/go/mail/%s", DefaultLinkPort, b64)
}

func validMailLinkID(id string) bool {
	if len(id) < 3 || len(id) > 300 {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r >= 0x7f || r == '<' || r == '>' || r == '"' || r == '\'' {
			return false
		}
	}
	return true
}

func bounceTarget(kind, value string) (dest, appName string) {
	switch kind {
	case "mail":
		id := strings.Trim(strings.TrimSpace(value), "<>")
		if !validMailLinkID(id) {
			return "", ""
		}
		return MessageLink(id), "Mail"
	case "drafts":
		if !uuidRe.MatchString(value) {
			return "", ""
		}
		return "drafts://open?uuid=" + value, "Drafts"
	default:
		return "", ""
	}
}

func bounceHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.URL.Path == "/health" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("jan-tools"))
		return
	}
	m := goPathRe.FindStringSubmatch(r.URL.Path)
	if len(m) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(m[2]); err == nil {
			if dest, app := bounceTarget(m[1], string(raw)); dest != "" {
				h := html.EscapeString(dest)
				js, _ := json.Marshal(dest)
				page := fmt.Sprintf("<!doctype html><meta charset=utf-8><meta name=viewport content='width=device-width'>"+
					"<meta http-equiv=refresh content='0;url=%s'><title>Open in %s</title>"+
					"<body style='font:16px -apple-system,sans-serif;padding:40px;color:#444'>"+
					"<p>Opening in %s…</p><p><a href='%s'>Open in %s</a></p>"+
					"<script>location.replace(%s)</script>", h, app, app, h, app, string(js))
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(page))
				return
			}
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("Not a link this page knows."))
}

// StartLinkServer starts the loopback bounce server on 127.0.0.1:8793 if it is
// not already running in this process or another local tool process.
func StartLinkServer() {
	linkServerOnce.Do(func() {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", DefaultLinkPort))
		if err != nil {
			return
		}
		srv := &http.Server{
			Handler:           http.HandlerFunc(bounceHandler),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			_ = srv.Serve(ln)
		}()
	})
}
