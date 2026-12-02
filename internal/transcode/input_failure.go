package transcode

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	errInputExhausted   = errors.New("transcode: input failed after bounded retries")
	errSessionExhausted = fmt.Errorf("transcode: session failure limit reached: %w", core.ErrEncoderExhausted)
	errSegmentExhausted = fmt.Errorf("transcode: segment failure limit reached: %w", core.ErrEncoderExhausted)
	errSessionStopped   = fmt.Errorf("transcode: session stopped: %w", core.ErrEncoderExhausted)
	errStartSuperseded  = errors.New("transcode: encoder start superseded")
	errStartInterrupted = errors.New("transcode: encoder start interrupted by retirement")
)

func writeSupersededMedia(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "superseded by a newer request", http.StatusServiceUnavailable)
}

func writeStartError(w http.ResponseWriter, err error) {
	if err == errStartInterrupted {
		writeSupersededMedia(w)
		return
	}
	if errors.Is(err, errPauseDraining) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "The paused stream is still releasing its resources. Try again shortly.", http.StatusServiceUnavailable)
		return
	}
	var capacity *EncoderCapacityError
	if errors.As(err, &capacity) {
		w.Header().Set("Retry-After", "5")
		http.Error(w, VideoEncoderCapacityText, http.StatusServiceUnavailable)
		return
	}
	if errors.Is(err, errSessionStopped) {
		http.Error(w, "session stopped", http.StatusGone)
		return
	}
	if errors.Is(err, core.ErrStreamLimit) {
		http.Error(w, "provider_busy", http.StatusTooManyRequests)
		return
	}
	if errors.Is(err, errInputExhausted) || errors.Is(err, core.ErrEncoderExhausted) {
		http.Error(w, "source unavailable", http.StatusBadGateway)
		return
	}
	http.Error(w, "transcoder failed to start", http.StatusInternalServerError)
}
