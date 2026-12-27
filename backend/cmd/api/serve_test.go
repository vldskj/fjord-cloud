package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// A change under way when the pod is told to stop still finishes, and its answer still goes out.
func TestServeFinishesRequestsUnderWayWhenStopped(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, server, listener, 10*time.Second) }()

	answer := make(chan string, 1)
	go func() {
		resp, err := http.Post("http://"+listener.Addr().String()+"/", "text/plain", nil)
		if err != nil {
			answer <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		answer <- string(body)
	}()
	<-started
	stop()
	select {
	case err := <-served:
		t.Fatalf("serve returned %v while a request was under way", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if got := <-answer; got != "done" {
		t.Fatalf("answer %q", got)
	}
	if err := <-served; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

// A read that streams, as a container's followed log, ends when the pod is told to stop instead of holding it up.
func TestServeEndsStreamingReadsWhenStopped(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	})}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, server, listener, 10*time.Second) }()
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String() + "/logs?follow=1")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-started
	stop()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve waited for a streaming read")
	}
}

// While a change finishes, the pod stays ready: a Service drops the connections of a pod that is not, and the
// answer to the change with them. New requests are turned away meanwhile, and the health check still answers.
func TestServeStaysReadyWhileChangesFinish(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = io.WriteString(w, "ok")
			return
		}
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, server, listener, 10*time.Second) }()
	base := "http://" + listener.Addr().String()
	answer := make(chan string, 1)
	go func() {
		resp, err := http.Post(base+"/change", "text/plain", nil)
		if err != nil {
			answer <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		answer <- string(body)
	}()
	<-started
	stop()
	time.Sleep(100 * time.Millisecond)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 20 * time.Second}
	resp, err := client.Get(base + "/healthz")
	if err != nil {
		t.Fatalf("health check while a change finishes: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health check answered %d", resp.StatusCode)
	}
	resp, err = client.Post(base+"/other", "text/plain", nil)
	if err != nil {
		t.Fatalf("new change while stopping: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("new change answered %d, want 503", resp.StatusCode)
	}
	close(release)
	if got := <-answer; got != "done" {
		t.Fatalf("answer %q", got)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not end after the change finished")
	}
}
