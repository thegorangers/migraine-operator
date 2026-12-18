// Command faultproxy is a test-only PostgreSQL TCP proxy used by the Kind e2e
// suite to drop client connections immediately before or after a specific SQL
// statement. It lives in testdata so no production binary includes it.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
)

type faultRule struct {
	mu        sync.Mutex
	mode      string
	needle    string
	triggered bool
}

type ruleSnapshot struct {
	Mode      string `json:"mode"`
	Needle    string `json:"needle"`
	Armed     bool   `json:"armed"`
	Triggered bool   `json:"triggered"`
}

func (r *faultRule) arm(mode, needle string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mode = mode
	r.needle = needle
	r.triggered = false
}

func (r *faultRule) snapshot() ruleSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ruleSnapshot{
		Mode:      r.mode,
		Needle:    r.needle,
		Armed:     r.mode != "" && !r.triggered,
		Triggered: r.triggered,
	}
}

func (r *faultRule) match(query []byte) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode == "" || r.triggered || !bytes.Contains(query, []byte(r.needle)) {
		return ""
	}
	r.triggered = true
	return r.mode
}

func main() {
	upstream := os.Getenv("UPSTREAM_ADDR")
	if upstream == "" {
		log.Fatal("UPSTREAM_ADDR is required")
	}
	rule := &faultRule{}

	go func() {
		ln, err := net.Listen("tcp", ":5432")
		if err != nil {
			log.Fatalf("listen postgres: %v", err)
		}
		for {
			client, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go proxyConn(client, upstream, rule)
		}
	}()

	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	http.HandleFunc("/arm", func(w http.ResponseWriter, req *http.Request) {
		mode := req.URL.Query().Get("mode")
		needle := req.URL.Query().Get("needle")
		if mode != "before" && mode != "after" || needle == "" {
			http.Error(w, "mode (before|after) and needle are required", http.StatusBadRequest)
			return
		}
		rule.arm(mode, needle)
		w.WriteHeader(http.StatusNoContent)
	})
	http.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rule.snapshot())
	})
	log.Fatal(http.ListenAndServe(":8080", nil))
}

func proxyConn(client net.Conn, upstreamAddr string, rule *faultRule) {
	defer func() { _ = client.Close() }()
	upstream, err := net.Dial("tcp", upstreamAddr)
	if err != nil {
		return
	}
	defer func() { _ = upstream.Close() }()

	if err := relayStartup(client, upstream); err != nil {
		return
	}

	var dropResponse atomic.Bool
	go func() {
		_ = forwardServer(client, upstream, &dropResponse)
		_ = client.Close()
		_ = upstream.Close()
	}()

	for {
		typ, payload, readErr := readMessage(client)
		if readErr != nil {
			return
		}
		if typ == 'Q' || typ == 'P' {
			if mode := rule.match(payload); mode == "before" {
				return
			} else if mode == "after" {
				dropResponse.Store(true)
			}
		}
		if _, writeErr := upstream.Write(encodeMessage(typ, payload)); writeErr != nil {
			return
		}
	}
}

func relayStartup(client, upstream net.Conn) error {
	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(client, lenBuf[:]); err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(lenBuf[:])
		if size < 8 || size > 1<<20 {
			return errors.New("invalid startup packet size")
		}
		body := make([]byte, size-4)
		if _, err := io.ReadFull(client, body); err != nil {
			return err
		}
		if _, err := upstream.Write(append(lenBuf[:], body...)); err != nil {
			return err
		}
		code := binary.BigEndian.Uint32(body[:4])
		if code != 80877103 && code != 80877104 {
			return nil
		}
		var reply [1]byte
		if _, err := io.ReadFull(upstream, reply[:]); err != nil {
			return err
		}
		if _, err := client.Write(reply[:]); err != nil {
			return err
		}
	}
}

func readMessage(conn net.Conn) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(hdr[1:5])
	if size < 4 || size > 64<<20 {
		return 0, nil, errors.New("unexpected message length")
	}
	payload := make([]byte, size-4)
	_, err := io.ReadFull(conn, payload)
	return hdr[0], payload, err
}

func encodeMessage(typ byte, payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = typ
	binary.BigEndian.PutUint32(out[1:5], uint32(len(payload)+4))
	copy(out[5:], payload)
	return out
}

func forwardServer(client, upstream net.Conn, dropResponse *atomic.Bool) error {
	for {
		var hdr [5]byte
		if _, err := io.ReadFull(upstream, hdr[:]); err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(hdr[1:5])
		if size < 4 || size > 64<<20 {
			return errors.New("invalid server message length")
		}
		payload := make([]byte, size-4)
		if _, err := io.ReadFull(upstream, payload); err != nil {
			return err
		}
		if _, err := client.Write(append(hdr[:], payload...)); err != nil {
			return err
		}
		if hdr[0] == 'Z' && dropResponse.CompareAndSwap(true, false) {
			// ReadyForQuery proves the unwrapped SQL committed on PostgreSQL;
			// kill the session before the next bookkeeping statement runs.
			return nil
		}
	}
}
