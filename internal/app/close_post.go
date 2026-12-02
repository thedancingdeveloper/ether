package app

import (
	"bytes"
	"io"
	"net/http"
	"time"
)

// readClosingPOSTBody consumes small, fixed-length bodies before dispatching.
// net/http skips its usual drain for these closing requests. Unread bytes in
// the socket can turn the final close into a TCP reset and truncate the reply.
func readClosingPOSTBody(next http.Handler) http.Handler {
	const maxBody = 64 << 10
	const readTimeout = 2 * time.Second

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Leave Expect handling to the route and net/http: the client may
		// still be waiting for permission to send its body.
		if r.Method == http.MethodPost && r.ProtoMajor == 1 && r.Close &&
			r.ContentLength > 0 && r.ContentLength <= maxBody && r.Header.Get("Expect") == "" {
			controller := http.NewResponseController(w)
			if controller.SetReadDeadline(time.Now().Add(readTimeout)) == nil {
				body := make([]byte, r.ContentLength)
				_, err := io.ReadFull(r.Body, body)
				_ = controller.SetReadDeadline(time.Time{})
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
		}
		next.ServeHTTP(w, r)
	})
}
