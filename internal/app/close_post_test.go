package app

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestClosingPOSTDeliversCompleteResponse(t *testing.T) {
	if os.Getenv("ETHER_TEST_CLOSE_POST") != "1" {
		t.Skip("set ETHER_TEST_CLOSE_POST=1 to run the TCP stress test")
	}

	payload := strings.Repeat("library response\n", 1024)
	headersRead := make(chan struct{}, 1)
	bodySent := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ether/api/libraries/list", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "read-body" {
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "{}" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, payload)
	})
	handler := readClosingPOSTBody(mux)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case headersRead <- struct{}{}:
		case <-done:
			return
		}
		select {
		case <-bodySent:
			handler.ServeHTTP(w, r)
		case <-done:
		}
	}))
	defer server.Close()
	defer close(done)

	for i := range 200 {
		path := "/ether/api/libraries/list"
		if i%2 == 1 {
			path += "?read-body"
		}
		if err := closingPOST(server.Listener.Addr().String(), path, payload, headersRead, bodySent); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
}

func closingPOST(addr, path, payload string, headersRead <-chan struct{}, bodySent chan<- struct{}) error {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nContent-Length: 2\r\n\r\n", path); err != nil {
		return err
	}

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-headersRead:
	case <-timer.C:
		return fmt.Errorf("server did not receive the headers")
	}
	// Keep the body out of the server's header buffer. It arrives in its
	// own write after net/http has parsed the headers.
	_, err = io.WriteString(conn, "{}")
	bodySent <- struct{}{}
	if err != nil {
		return err
	}

	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("read response body after %d bytes: %w", len(body), err)
	}
	if response.StatusCode != http.StatusOK || string(body) != payload {
		return fmt.Errorf("unexpected response status %d, body length %d", response.StatusCode, len(body))
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return fmt.Errorf("expected clean connection close, got %v", err)
	}
	return nil
}
