package app

import (
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/unsady/den/internal/api"
	"github.com/unsady/den/internal/transcribe"
)

// dictationIdle drops a dictation that no audio has reached for this long:
// the app that started it is gone.
const dictationIdle = 2 * time.Minute

// dictation is one the app streams while the user speaks.
type dictation struct {
	*transcribe.Dictation
	idle *time.Timer
}

// startDictation opens a dictation for the app to stream audio to: 16 kHz
// mono 16-bit PCM, heard piece by piece while the user speaks.
func (s *Server) startDictation(w http.ResponseWriter, r *http.Request) error {
	d, err := transcribe.Start(s.cfg)
	if errors.Is(err, transcribe.ErrNotConfigured) {
		return api.Status(http.StatusConflict, err)
	}
	if err != nil {
		return err
	}

	id := rand.Text()
	s.mu.Lock()
	s.dictations[id] = &dictation{Dictation: d, idle: time.AfterFunc(dictationIdle, func() { s.dropDictation(id) })}
	s.mu.Unlock()
	return api.JSON(w, http.StatusOK, map[string]string{"id": id})
}

// dictation finds the dictation of the request's id.
func (s *Server) dictation(r *http.Request) (*dictation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.dictations[r.PathValue("id")]
	if !ok {
		return nil, api.Errorf(http.StatusNotFound, "no such dictation")
	}
	return d, nil
}

// addDictation appends the audio in the body to a dictation.
func (s *Server) addDictation(w http.ResponseWriter, r *http.Request) error {
	d, err := s.dictation(r)
	if err != nil {
		return err
	}
	audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDictation))
	if err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	d.idle.Reset(dictationIdle)
	if err := d.Add(audio); err != nil {
		return api.Status(http.StatusBadRequest, err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// endDictation answers with what the whole dictation says, once its last
// piece is heard.
func (s *Server) endDictation(w http.ResponseWriter, r *http.Request) error {
	d, err := s.dictation(r)
	if err != nil {
		return err
	}
	d.idle.Stop()
	defer s.dropDictation(r.PathValue("id"))

	text, err := d.Finish(r.Context())
	if err != nil {
		return err
	}
	return api.JSON(w, http.StatusOK, map[string]string{"text": text})
}

// cancelDictation drops a dictation the user let go.
func (s *Server) cancelDictation(w http.ResponseWriter, r *http.Request) error {
	s.dropDictation(r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) dropDictation(id string) {
	s.mu.Lock()
	d, ok := s.dictations[id]
	delete(s.dictations, id)
	s.mu.Unlock()
	if ok {
		d.idle.Stop()
		d.Cancel()
	}
}
