package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The browser extension and local companion share this loopback endpoint.
const localHost = "127.0.0.1:49731"
const localURL = "http://" + localHost

//go:embed download.html
var pageHTML string

type browserDownloads struct {
	devices     [2]string
	clients     [2]*http.Client
	token       string
	slots       chan struct{}
	probes      chan struct{}
	mu          sync.Mutex
	transfers   []*transferProgress
	bytes       [2]int64
	activeSince time.Time
	elapsed     time.Duration
	history     speedHistory
}

func randomToken() string {
	var token [16]byte
	rand.Read(token[:])
	return hex.EncodeToString(token[:])
}

func serveDownloads(ctx context.Context, devices [2]string, open bool) error {
	for _, name := range devices {
		link, err := net.InterfaceByName(name)
		if err != nil {
			return err
		}
		if _, err := linkIPv4(link); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	l, err := net.Listen("tcp4", localHost)
	if err != nil {
		return fmt.Errorf("cannot open local download page. Check whether LinkBond is already running: %w", err)
	}
	defer l.Close()
	b := &browserDownloads{
		devices: devices,
		clients: [2]*http.Client{downloadClient(devices[0]), downloadClient(devices[1])},
		token:   randomToken(),
		slots:   make(chan struct{}, 4),
		probes:  make(chan struct{}, 4),
	}
	for _, c := range b.clients {
		defer c.CloseIdleConnections()
	}
	s := &http.Server{
		Handler:           b.handler(),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	log.Printf("Local downloads on %s + %s. iPad traffic uses cellular data.", devices[0], devices[1])
	log.Printf("Open %s in your browser or use the LinkBond extension. Ctrl-C stops downloads.", localURL)
	if open {
		go func() {
			if err := exec.CommandContext(ctx, "/usr/bin/open", "-a", "Safari", localURL).Run(); err != nil {
				log.Printf("Open %s manually in Safari.", localURL)
			}
		}()
	}
	err = s.Serve(l)
	if ctx.Err() != nil {
		log.Print("LinkBond stopped.")
		return nil
	}
	return err
}

func (b *browserDownloads) handler() http.Handler {
	page := template.Must(template.New("download").Parse(pageHTML))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// With no-referrer, WebKit sends Origin: null on same-origin POSTs.
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", fmt.Sprintf("default-src 'none'; style-src 'nonce-%[1]s'; script-src 'nonce-%[1]s'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'", b.token))
		page.Execute(w, struct{ Token, Ethernet, USB string }{b.token, b.devices[0], b.devices[1]})
	})
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"token": b.token})
	})
	mux.HandleFunc("POST /api/prepare", b.prepare)
	mux.HandleFunc("GET /api/progress", b.progress)
	mux.HandleFunc("POST /api/cancel/{id}", b.cancelTransfer)
	mux.HandleFunc("POST /api/clear", b.clearFinished)
	mux.HandleFunc("GET /file/{ticket}", b.file)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		if r.Host != localHost {
			http.Error(w, "Invalid host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			origin := r.Header.Get("Origin")
			if origin != "" && origin != localURL {
				u, err := url.Parse(origin)
				extensionAPI := r.URL.Path == "/api/session" || r.URL.Path == "/api/prepare"
				if !extensionAPI || err != nil || u.Host == "" || u.User != nil ||
					(u.Scheme != "safari-web-extension" && u.Scheme != "chrome-extension") {
					http.Error(w, "Invalid origin", http.StatusForbidden)
					return
				}
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Linkbond-Token")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
				if r.Method == "OPTIONS" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			if r.URL.Path != "/api/session" && r.Header.Get("X-Linkbond-Token") != b.token {
				http.Error(w, "Reload the LinkBond page to start a new session.", http.StatusForbidden)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (b *browserDownloads) prepare(w http.ResponseWriter, r *http.Request) {
	var input struct{ URL string }
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&input)
	u, urlErr := url.Parse(input.URL)
	if err != nil || urlErr != nil || !directURL(u) {
		http.Error(w, "Enter a direct public HTTPS file link.", http.StatusBadRequest)
		return
	}
	select {
	case b.probes <- struct{}{}:
		defer func() { <-b.probes }()
	default:
		http.Error(w, "LinkBond is busy. Try again shortly.", http.StatusTooManyRequests)
		return
	}
	u.Fragment = ""
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	device := b.devices[0]
	f, err := probe(ctx, b.clients[0], u.String())
	if err == nil {
		// Verify access to the same file over cellular before offering a download.
		device = b.devices[1]
		err = f.fetch(ctx, b.clients[1], f.size-1, f.size-1, io.Discard)
	}
	if err != nil {
		msg := fmt.Sprintf("Use a regular browser download for this link (%s: %v).", device, err)
		var networkErr net.Error
		if errors.As(err, &networkErr) && networkErr.Timeout() {
			msg = fmt.Sprintf("File check timed out on %s. Check the connection and try again.", device)
		}
		log.Print(msg)
		http.Error(w, msg, http.StatusUnprocessableEntity)
		return
	}
	id := randomToken()
	b.mu.Lock()
	if len(b.transfers) >= 84 {
		b.mu.Unlock()
		http.Error(w, "Download queue is full. Wait for a file to finish.", http.StatusTooManyRequests)
		return
	}
	t := b.queueFile(id, f)
	b.mu.Unlock()
	time.AfterFunc(90*time.Second, func() { b.expireTicket(t) })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"path": "/file/" + id})
}

func (b *browserDownloads) file(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("ticket")
	b.mu.Lock()
	t := b.findTransfer(id)
	if t == nil || t.ticket == nil {
		b.mu.Unlock()
		http.Error(w, "Download expired. Open the original link again.", http.StatusGone)
		return
	}
	f := *t.ticket
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if r.Method == "GET" {
		t.ticket = nil
		t.cancel = cancel
	}
	b.mu.Unlock()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.name}))
	w.Header().Set("Content-Length", strconv.FormatInt(f.size, 10))
	if r.Method == "HEAD" {
		return
	}
	// Start the browser's native download even if this file has to wait for a slot.
	stream := http.NewResponseController(w)
	err := stream.Flush()
	if err == nil {
		err = b.streamDownload(ctx, w, f, t)
	}
	if err == nil {
		err = stream.Flush()
	}
	b.mu.Lock()
	b.finishTransfer(t, err, ctx.Err() != nil)
	b.mu.Unlock()
	if err != nil {
		log.Printf("Download interrupted (%v). Open the original link to retry.", err)
		// The browser must see a broken transfer, never a successful partial file.
		panic(http.ErrAbortHandler)
	}
}
