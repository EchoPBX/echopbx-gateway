package httpserver

// The sync program on the Asterisk machine has no session: it shows a token,
// polls the manifest of every tenant's sounds, downloads them and reports what
// it holds.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
	"go.uber.org/zap"
)

const (
	// syncSilence is how long after its last report the program counts as
	// connected.
	syncSilence = time.Minute
	// A report lists every tenant's files, about 115 bytes each.
	maxSyncReport = 16 << 20
)

// SetMusicReloader sets what makes Asterisk re-read its music-on-hold classes.
// Without it no collection becomes ready.
func (s *Server) SetMusicReloader(reloader interface{ ReloadMusic(context.Context) error }) {
	s.musicReloader = reloader
}

func (s *Server) soundSyncRoutes() {
	s.r.Get("/v1/sync/sounds", s.syncRoute(s.syncManifest))
	s.r.Get("/v1/sync/sounds/{soundID}", s.syncRoute(s.syncSound))
	s.r.Post("/v1/sync/sounds/report", s.syncRoute(s.syncSounds))
}

// syncRoute requires the sync token. What is behind it spans all tenants.
func (s *Server) syncRoute(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := s.cfg.Sync.Token
		if len(token) < config.MinSyncToken {
			http.NotFound(w, r)
			return
		}
		if !s.secureTransportAllowed(r) {
			http.Error(w, "secure transport required", http.StatusForbidden)
			return
		}
		given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if s.extensions == nil {
			http.Error(w, "sound service unavailable", http.StatusServiceUnavailable)
			return
		}
		next(w, r)
	}
}

// syncUnavailable answers when the database cannot be read. It is never an
// empty manifest, which would have the program delete every file.
func (s *Server) syncUnavailable(w http.ResponseWriter, err error) {
	s.log.Warn("sound sync failed", zap.Error(err))
	http.Error(w, "sound service unavailable", http.StatusServiceUnavailable)
}

func (s *Server) syncManifest(w http.ResponseWriter, r *http.Request) {
	manifest, err := s.extensions.SoundManifest(r.Context())
	if err != nil {
		s.syncUnavailable(w, err)
		return
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		s.syncUnavailable(w, err)
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	// A proxy that compresses the body marks the tag as weak.
	for _, known := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		if strings.TrimPrefix(strings.TrimSpace(known), "W/") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (s *Server) syncSound(w http.ResponseWriter, r *http.Request) {
	data, err := s.extensions.SoundDataAnyTenant(r.Context(), chiURLParam(r, "soundID"))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "sound not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.syncUnavailable(w, err)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// syncSounds takes a report and, once it holds the music of the manifest, has
// Asterisk reload it. A failed reload is tried again on the next report.
func (s *Server) syncSounds(w http.ResponseWriter, r *http.Request) {
	var report sounds.Report
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSyncReport)).Decode(&report)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "the report is over 16 MB", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "invalid report", http.StatusBadRequest)
		return
	}
	s.syncMu.Lock()
	s.syncReport, s.syncReportAt = report, time.Now()
	s.syncMu.Unlock()
	manifest, err := s.extensions.SoundManifest(r.Context())
	if err != nil {
		s.syncUnavailable(w, err)
		return
	}
	if revision := manifest.MusicRevision(); report.MusicRevision == revision {
		s.reloadMusic(r.Context(), revision)
	}
	w.WriteHeader(http.StatusNoContent)
}

// reloadMusic reloads unless Asterisk already has this revision, or another
// report is reloading: the next one then tries again.
func (s *Server) reloadMusic(ctx context.Context, revision string) {
	if s.musicReloader == nil || !s.musicReloadMu.TryLock() {
		return
	}
	defer s.musicReloadMu.Unlock()
	if s.reloadedRevision() == revision {
		return
	}
	err := s.musicReloader.ReloadMusic(ctx)
	if err != nil {
		// What Asterisk holds now is not known, so even the revision it had
		// before is reloaded again.
		s.log.Warn("reload music on hold failed", zap.Error(err))
		revision = ""
	}
	s.syncMu.Lock()
	s.reloadedMusic = revision
	s.syncMu.Unlock()
}

func (s *Server) reloadedRevision() string {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.reloadedMusic
}

// heldFiles is the last report's files. The map is replaced, never changed, so
// it is read without the lock.
func (s *Server) heldFiles() map[string]string {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return s.syncReport.Held
}

func (s *Server) syncConnected() bool {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	return !s.syncReportAt.IsZero() && time.Since(s.syncReportAt) < syncSilence
}

// readySoundView is a sound's view, ready when the Asterisk machine holds this
// audio of a prompt. Tracks are ready with their collection.
func (s *Server) readySoundView(sound extensions.Sound) soundView {
	view := soundViewOf(sound)
	view.Ready = view.Ref != "" && s.heldFiles()[sounds.PromptFile(sound.TenantNumber, sound.ID)] == sound.SHA256
	return view
}

// markReadyCollections marks the collections whose every track is held, once
// Asterisk has reloaded the music as it is now.
func (s *Server) markReadyCollections(ctx context.Context, views []collectionView) error {
	reloaded := s.reloadedRevision()
	if reloaded == "" {
		return nil
	}
	manifest, err := s.extensions.SoundManifest(ctx)
	if err != nil || manifest.MusicRevision() != reloaded {
		return err
	}
	held := s.heldFiles()
	ready := map[string]bool{}
	for _, class := range manifest.Classes {
		ready[class.Name] = true
		for _, f := range class.Files {
			ready[class.Name] = ready[class.Name] && held[f.Path] == f.SHA256
		}
	}
	for i := range views {
		views[i].Ready = ready[views[i].Class]
	}
	return nil
}
