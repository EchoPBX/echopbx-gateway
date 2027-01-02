package httpserver

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
	"github.com/lib/pq"
	"go.uber.org/zap"
)

type soundView struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Kind         string  `json:"kind"`
	CollectionID string  `json:"collectionId"`
	Seconds      float64 `json:"seconds"`
	// Ref is the name a call flow plays; tracks have none.
	Ref   string `json:"ref"`
	Ready bool   `json:"ready"`
}

type collectionView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Class  string `json:"class"`
	Tracks int    `json:"tracks"`
	Ready  bool   `json:"ready"`
}

type soundSync struct {
	Connected bool `json:"connected"`
}

// Nothing is ready until the sounds reach Asterisk.
func soundViewOf(s extensions.Sound) soundView {
	view := soundView{ID: s.ID, Name: s.Name, Kind: s.Kind, CollectionID: s.CollectionID, Seconds: float64(s.Millis) / 1000}
	if s.Kind == "prompt" {
		view.Ref = sounds.PromptName(s.TenantNumber, s.ID)
	}
	return view
}

func collectionViewOf(c extensions.Collection) collectionView {
	return collectionView{ID: c.ID, Name: c.Name, Class: sounds.ClassName(c.TenantNumber, c.Key), Tracks: c.Tracks}
}

func (s *Server) soundStore(w http.ResponseWriter) bool {
	if s.extensions == nil {
		http.Error(w, "sound service unavailable", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// mayReadSounds also lets in those who choose sounds for a flow or a queue.
func (s *Server) mayReadSounds(w http.ResponseWriter, r *http.Request) bool {
	return s.requireAnyPermission(w, r, "sounds.manage", "dialplans.manage", "queues.manage") && s.soundStore(w)
}

func (s *Server) mayChangeSounds(w http.ResponseWriter, r *http.Request) bool {
	return s.requirePermission(w, r, "sounds.manage") && s.requireConfigOrigin(w, r, false) && s.soundStore(w)
}

// soundName trims a name and answers the request when it cannot be used.
func soundName(w http.ResponseWriter, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 80 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		http.Error(w, "give it a name of 1 to 80 characters", http.StatusBadRequest)
		return "", false
	}
	return name, true
}

func decodeName(w http.ResponseWriter, r *http.Request) (string, bool) {
	var input struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return "", false
	}
	return soundName(w, input.Name)
}

// readAudio reads an uploaded WAV and returns it normalised, with its length. It
// answers the request itself when it reports false.
func (s *Server) readAudio(w http.ResponseWriter, r *http.Request) ([]byte, int, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, sounds.MaxUpload))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "the file is over 20 MB", http.StatusRequestEntityTooLarge)
		return nil, 0, false
	}
	if err != nil {
		http.Error(w, "the upload was interrupted", http.StatusBadRequest)
		return nil, 0, false
	}
	wav, length, err := sounds.Normalize(raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, 0, false
	}
	return wav, int(length / time.Millisecond), true
}

func (s *Server) listSounds(w http.ResponseWriter, r *http.Request) {
	if !s.mayReadSounds(w, r) {
		return
	}
	list, err := s.extensions.ListSounds(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	out := make([]soundView, len(list))
	for i, sound := range list {
		out[i] = soundViewOf(sound)
	}
	writeJSON(w, struct {
		Sounds []soundView `json:"sounds"`
		Sync   soundSync   `json:"sync"`
	}{Sounds: out})
}

func (s *Server) addSound(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	query := r.URL.Query()
	name, ok := soundName(w, query.Get("name"))
	if !ok {
		return
	}
	kind, collection := query.Get("kind"), query.Get("collection")
	if (kind != "prompt" && kind != "music") || (kind == "music") != (collection != "") {
		http.Error(w, "say whether it is a prompt, or music and in which collection", http.StatusBadRequest)
		return
	}
	data, millis, ok := s.readAudio(w, r)
	if !ok {
		return
	}
	added, err := s.extensions.AddSound(r.Context(), requestTenant(r).Tenant.ID,
		extensions.Sound{Name: name, Kind: kind, CollectionID: collection, Millis: millis}, data)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, soundViewOf(added))
}

func (s *Server) replaceSound(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	data, millis, ok := s.readAudio(w, r)
	if !ok {
		return
	}
	saved, err := s.extensions.ReplaceSound(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "soundID"), data, millis)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	writeJSON(w, soundViewOf(saved))
}

func (s *Server) renameSound(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	name, ok := decodeName(w, r)
	if !ok {
		return
	}
	saved, err := s.extensions.RenameSound(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "soundID"), name)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	writeJSON(w, soundViewOf(saved))
}

func (s *Server) deleteSound(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	if err := s.extensions.DeleteSound(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "soundID")); err != nil {
		s.writeSoundError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) soundAudio(w http.ResponseWriter, r *http.Request) {
	if !s.mayReadSounds(w, r) {
		return
	}
	data, err := s.extensions.SoundData(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "soundID"))
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	// The same address serves the new audio after a replacement.
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) listMusic(w http.ResponseWriter, r *http.Request) {
	if !s.mayReadSounds(w, r) {
		return
	}
	list, err := s.extensions.ListCollections(r.Context(), requestTenant(r).Tenant.ID)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	out := make([]collectionView, len(list))
	for i, c := range list {
		out[i] = collectionViewOf(c)
	}
	writeJSON(w, struct {
		Collections []collectionView `json:"collections"`
		HoldMusic   string           `json:"holdMusic"`
	}{Collections: out})
}

func (s *Server) saveCollection(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	name, ok := decodeName(w, r)
	if !ok {
		return
	}
	id := chiURLParam(r, "collectionID")
	saved, err := s.extensions.SaveCollection(r.Context(), requestTenant(r).Tenant.ID, extensions.Collection{ID: id, Name: name})
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	status := http.StatusOK
	if id == "" {
		status = http.StatusCreated
	}
	writeJSONStatus(w, status, collectionViewOf(saved))
}

func (s *Server) deleteCollection(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	if err := s.extensions.DeleteCollection(r.Context(), requestTenant(r).Tenant.ID, chiURLParam(r, "collectionID")); err != nil {
		s.writeSoundError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeSoundError(w http.ResponseWriter, err error) {
	var pqErr *pq.Error
	constraint := ""
	if errors.As(err, &pqErr) {
		constraint = pqErr.Constraint
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "sound or collection not found", http.StatusNotFound)
	case errors.Is(err, extensions.ErrSoundQuota):
		http.Error(w, "the 500 MB of sound storage are full; delete something first", http.StatusConflict)
	case constraint == "sounds_prompt_name_unique", constraint == "sounds_track_name_unique":
		http.Error(w, "a sound with that name already exists", http.StatusConflict)
	case constraint == "music_collections_name_unique":
		http.Error(w, "a collection with that name already exists", http.StatusConflict)
	default:
		s.log.Warn("sound request failed", zap.Error(err))
		http.Error(w, "unable to handle the sound", http.StatusInternalServerError)
	}
}
