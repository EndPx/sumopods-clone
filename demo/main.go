package main

import (
	_ "embed"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

//go:embed index.html
var page []byte

func main() {
	if len(os.Args) == 2 && os.Args[1] == "preview" {
		client := http.Client{Timeout: 2 * time.Second}
		response, err := client.Get("http://127.0.0.1:8080/")
		if err != nil {
			os.Exit(1)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, 65537))
		if err != nil || response.StatusCode != http.StatusOK || len(body) == 0 || len(body) > 65536 {
			os.Exit(1)
		}
		if _, err = os.Stdout.Write(body); err != nil {
			os.Exit(1)
		}
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
		log.Print("served Field Notes")
	})
	server := http.Server{Addr: "127.0.0.1:8080", Handler: mux, ReadHeaderTimeout: 3 * time.Second}
	if len(os.Args) == 2 && os.Args[1] == "serve-demo" {
		time.AfterFunc(30*time.Minute, func() { _ = server.Close() })
	}
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		os.Exit(1)
	}
}
