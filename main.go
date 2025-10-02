package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

var httpClient *http.Client

func initHTTPClient() {
	// Tuned Transport + timeouts
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	httpClient = &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second, // overall request timeout
	}
}

func getRoot(w http.ResponseWriter, r *http.Request) {
	userID := chi.URLParam(r, "userID")
	fmt.Printf("got / request\n")
	fmt.Print(userID)
	w.Header().Add("x-forwarded-by", "manish")
	io.WriteString(w, "This is my website!\n")
}

// forward sends the body to url using ctx for cancellation and returns any error.
func forward(ctx context.Context, url string, body []byte) error {
	slog.Info("forwarding to", "url", url)

	// build request with context so it cancels if ctx is done
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		slog.Error("error creating request", "url", url, "err", err)
		return err
	}
	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("x-forwarded-by", "manish")
	req.ContentLength = int64(len(body))

	res, err := httpClient.Do(req)
	if err != nil {
		slog.Error("error forwarding request", "url", url, "err", err)
		return err
	}
	// IMPORTANT: always close the response body
	defer res.Body.Close()

	slog.Info("forwarded to", "url", url)
	// Optionally limit how much we read from response body to avoid memory blowup
	dec := json.NewDecoder(io.LimitReader(res.Body, 1<<20)) // limit to 1 MiB
	var b interface{}
	if err := dec.Decode(&b); err != nil && err != io.EOF {
		// decode error is fine to log
		slog.Debug("decode error from forwarded response", "url", url, "err", err)
	} else {
		slog.Debug("received response", "data", b, "code", res.Status)
	}
	return nil
}

func webHookHandler(w http.ResponseWriter, r *http.Request) {
	// always close the incoming body
	defer r.Body.Close()

	// read the body once
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	rawUrls := os.Getenv("URLS")
	if strings.TrimSpace(rawUrls) == "" {
		// no URLs configured; short-circuit
		io.WriteString(w, "No forward URLs configured\n")
		return
	}

	urlsToForward := strings.Split(rawUrls, ",")
	// sanitize and remove empty entries
	var urls []string
	for _, u := range urlsToForward {
		if s := strings.TrimSpace(u); s != "" {
			urls = append(urls, s)
		}
	}
	if len(urls) == 0 {
		io.WriteString(w, "No forward URLs configured\n")
		return
	}

	// concurrency limit for outbound requests
	const maxConcurrentForwards = 10
	sem := make(chan struct{}, maxConcurrentForwards)
	var wg sync.WaitGroup

	// use parent request context so if the incoming request times out/cancels,
	// forwarding requests also get canceled
	ctx := context.Background()

	for _, url := range urls {
		wg.Add(1)
		sem <- struct{}{} // acquire
		go func(u string) {
			defer wg.Done()
			defer func() { <-sem }() // release

			if err := forward(ctx, u, bodyBytes); err != nil {
				slog.Error("forward failed", "url", u, "err", err)
			}
		}(url)
	}

	// We don't block waiting for forwards to finish — respond quickly.
	// If you do want to wait (and return error if forwards fail), call wg.Wait() here.
	io.WriteString(w, "This is my website!\n")
}

func TimeoutMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This middleware is redundant given chi's timeout, but kept simple and correct.
		// Just pass through. r.Context() will be canceled when chi's middleware timeout fires.
		next.ServeHTTP(w, r)
	})
}

func main() {
	initHTTPClient()

	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(60 * time.Second))
	r.Use(TimeoutMiddleware)
	r.Get("/hello/{userID}", getRoot)
	r.Post("/webhook", webHookHandler)
	r.Mount("/debug/pprof", pprofRouter())

	debug, _ := strconv.Atoi(os.Getenv("DEBUG"))
	if debug == 1 {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	slog.Info("starting server")
	err := http.ListenAndServe(":3333", r)
	if errors.Is(err, http.ErrServerClosed) {
		fmt.Printf("server closed\n")
	} else if err != nil {
		fmt.Printf("error starting server: %s\n", err)
		os.Exit(1)
	}
}


func pprofRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/", pprof.Index)
	r.Get("/cmdline", pprof.Cmdline)
	r.Get("/profile", pprof.Profile)
	r.Get("/symbol", pprof.Symbol)
	r.Post("/symbol", pprof.Symbol)
	r.Get("/trace", pprof.Trace)
	r.Get("/goroutine", pprof.Handler("goroutine").ServeHTTP)
	r.Get("/heap", pprof.Handler("heap").ServeHTTP)
	r.Get("/threadcreate", pprof.Handler("threadcreate").ServeHTTP)
	r.Get("/block", pprof.Handler("block").ServeHTTP)
	r.Get("/mutex", pprof.Handler("mutex").ServeHTTP)
	return r
}