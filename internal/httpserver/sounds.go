package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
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
	// Configured says the gateway has the token the sync program signs in with.
	Configured bool `json:"configured"`
}

// soundViewOf leaves Ready false; see readySoundView.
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
		out[i] = s.readySoundView(sound)
	}
	writeJSON(w, struct {
		Sounds []soundView `json:"sounds"`
		Sync   soundSync   `json:"sync"`
	}{Sounds: out, Sync: soundSync{
		Connected:  s.syncConnected(),
		Configured: len(s.cfg.Sync.Token) >= config.MinSyncToken,
	}})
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
	writeJSONStatus(w, http.StatusCreated, s.readySoundView(added))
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
	writeJSON(w, s.readySoundView(saved))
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
	writeJSON(w, s.readySoundView(saved))
}

// checkSoundRefs refuses a sound name that could reach another tenant's audio:
// one with "..", or one of EchoPBX's own that is not a prompt of this tenant.
// Other names are Asterisk's. The caller holds asteriskMu until what names the
// sounds is saved, so that none of them is deleted in between.
func (s *Server) checkSoundRefs(ctx context.Context, tenantID string, names ...string) error {
	var own map[string]bool
	for _, name := range names {
		if strings.Contains(name, "..") {
			return fmt.Errorf(`%w: a sound name cannot contain ".."`, dialplan.ErrInvalid)
		}
		if !sounds.Reserved(name) {
			continue
		}
		if own == nil {
			list, err := s.extensions.ListSounds(ctx, tenantID)
			if err != nil {
				return err
			}
			own = map[string]bool{}
			for _, sound := range list {
				if ref := soundViewOf(sound).Ref; ref != "" {
					own[ref] = true
				}
			}
		}
		if !own[name] {
			return fmt.Errorf("%w: the sound %s is not in your library; choose another", dialplan.ErrInvalid, name)
		}
	}
	return nil
}

// checkMusicClass refuses a class of EchoPBX's own that is not a collection of
// this tenant with at least one track. The caller holds asteriskMu.
func (s *Server) checkMusicClass(ctx context.Context, tenantID, class string) error {
	if !sounds.Reserved(class) {
		return nil
	}
	list, err := s.extensions.ListCollections(ctx, tenantID)
	if err != nil {
		return err
	}
	for _, c := range list {
		if collectionViewOf(c).Class == class && c.Tracks > 0 {
			return nil
		}
	}
	return fmt.Errorf("%w: the music %s is not a collection of yours with a track; choose another", dialplan.ErrInvalid, class)
}

// refuseUsed answers when something still uses what is to be deleted.
func (s *Server) refuseUsed(w http.ResponseWriter, users []string, err error) bool {
	switch {
	case err != nil:
		s.writeSoundError(w, err)
	case len(users) > 0:
		http.Error(w, "in use by "+strings.Join(users, ", ")+"; change that first", http.StatusConflict)
	default:
		return false
	}
	return true
}

// soundUsers names what would break without the sound: a prompt is played by
// name, and a collection in use needs its last track. A sound that is not found
// is sql.ErrNoRows, so that no way of writing an ID skips the check.
func (s *Server) soundUsers(ctx context.Context, tenantID, id string) ([]string, error) {
	list, err := s.extensions.ListSounds(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(sound extensions.Sound) bool { return strings.EqualFold(sound.ID, id) })
	if i < 0 {
		return nil, sql.ErrNoRows
	}
	if ref := soundViewOf(list[i]).Ref; ref != "" {
		return s.extensions.SoundUsers(ctx, tenantID, ref)
	}
	collections, err := s.extensions.ListCollections(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, c := range collections {
		if c.ID == list[i].CollectionID && c.Tracks <= 1 {
			return s.extensions.MusicUsers(ctx, tenantID, c.ID, collectionViewOf(c).Class)
		}
	}
	return nil, nil
}

func (s *Server) collectionUsers(ctx context.Context, tenantID, id string) ([]string, error) {
	list, err := s.extensions.ListCollections(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		if strings.EqualFold(c.ID, id) {
			return s.extensions.MusicUsers(ctx, tenantID, c.ID, collectionViewOf(c).Class)
		}
	}
	return nil, sql.ErrNoRows
}

func (s *Server) deleteSound(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	tenantID, id := requestTenant(r).Tenant.ID, chiURLParam(r, "soundID")
	// Held so that nothing is saved with the sound between the check and the delete.
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	users, err := s.soundUsers(r.Context(), tenantID, id)
	if s.refuseUsed(w, users, err) {
		return
	}
	if err := s.extensions.DeleteSound(r.Context(), tenantID, id); err != nil {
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
	tenantID := requestTenant(r).Tenant.ID
	list, err := s.extensions.ListCollections(r.Context(), tenantID)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	out := make([]collectionView, len(list))
	for i, c := range list {
		out[i] = collectionViewOf(c)
	}
	if err := s.markReadyCollections(r.Context(), out); err != nil {
		s.writeSoundError(w, err)
		return
	}
	holdMusic, err := s.extensions.HoldCollectionID(r.Context(), tenantID)
	if err != nil {
		s.writeSoundError(w, err)
		return
	}
	writeJSON(w, struct {
		Collections []collectionView `json:"collections"`
		HoldMusic   string           `json:"holdMusic"`
	}{Collections: out, HoldMusic: holdMusic})
}

// chooseHoldMusic makes one of the tenant's collections the music its phones
// play on hold, and publishes it to every phone. An empty collectionId goes back
// to the default. The choice is saved before Asterisk is updated, so a failed
// update is retried by choosing again.
func (s *Server) chooseHoldMusic(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	var input struct {
		CollectionID string `json:"collectionId"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	tenant := requestTenant(r).Tenant
	ctx := r.Context()
	// Held so that the collection cannot be deleted between the check and the
	// save, as for the queues.
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	collectionID, class := "", ""
	if input.CollectionID != "" {
		list, err := s.extensions.ListCollections(ctx, tenant.ID)
		if err != nil {
			s.writeSoundError(w, err)
			return
		}
		i := slices.IndexFunc(list, func(c extensions.Collection) bool { return strings.EqualFold(c.ID, input.CollectionID) })
		if i < 0 {
			http.Error(w, "choose one of your collections", http.StatusBadRequest)
			return
		}
		collectionID, class = list[i].ID, collectionViewOf(list[i]).Class
		if err := s.checkMusicClass(ctx, tenant.ID, class); err != nil {
			http.Error(w, strings.TrimPrefix(err.Error(), dialplan.ErrInvalid.Error()+": "), http.StatusBadRequest)
			return
		}
	}
	if err := s.extensions.SetHoldMusic(ctx, tenant.ID, collectionID); err != nil {
		s.writeSoundError(w, err)
		return
	}
	if s.realtimeProjector != nil {
		if err := s.publishHoldMusic(ctx, tenant.ID, class); err != nil {
			s.log.Warn("publish hold music failed", zap.Error(err))
			http.Error(w, "saved, but Asterisk could not be updated; choose it again to retry", http.StatusBadGateway)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// publishHoldMusic writes the hold class to each of the tenant's phones. The
// caller holds asteriskMu.
func (s *Server) publishHoldMusic(ctx context.Context, tenantID, class string) error {
	ids, err := s.extensions.PhoneEndpoints(ctx, tenantID)
	if err != nil {
		return err
	}
	return s.realtimeProjector.SetMohSuggest(ctx, ids, class)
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
	view := []collectionView{collectionViewOf(saved)}
	// The change is saved, so failing to tell whether it is ready is no error.
	if err := s.markReadyCollections(r.Context(), view); err != nil {
		s.log.Warn("sound readiness failed", zap.Error(err))
	}
	writeJSONStatus(w, status, view[0])
}

func (s *Server) deleteCollection(w http.ResponseWriter, r *http.Request) {
	if !s.mayChangeSounds(w, r) {
		return
	}
	tenantID, id := requestTenant(r).Tenant.ID, chiURLParam(r, "collectionID")
	s.asteriskMu.Lock()
	defer s.asteriskMu.Unlock()
	users, err := s.collectionUsers(r.Context(), tenantID, id)
	if s.refuseUsed(w, users, err) {
		return
	}
	if err := s.extensions.DeleteCollection(r.Context(), tenantID, id); err != nil {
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
