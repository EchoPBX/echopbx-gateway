// Package soundsync mirrors the gateway's sounds onto the Asterisk machine. It
// writes and deletes only under its two directories, deletes only after a
// complete, valid answer from the gateway, and keeps a class's old music until
// at least one of its listed tracks is there.
package soundsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
)

const (
	defaultSoundsDir = "/var/lib/asterisk/sounds/echopbx"
	defaultStateDir  = "/var/lib/asterisk/echopbx"
	musicDir         = "music"
	classFile        = "musiconhold.conf"
	tempPrefix       = ".tmp-"

	maxManifest = 16 << 20
)

var (
	promptDirName = regexp.MustCompile(`^t[0-9]{3}$`)
	className     = regexp.MustCompile(`^echopbx-t[0-9]{3}-m[0-9]+$`)
	soundFileName = regexp.MustCompile(`^[0-9a-f]{32}\.wav16$`)
	soundIDForm   = regexp.MustCompile(`^[0-9a-fA-F-]{1,64}$`)
	hashForm      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Config says where the gateway is and where the files go.
type Config struct {
	URL, Token, SoundsDir, StateDir, ConfStateDir string
	Every                                         time.Duration
}

// Agent keeps the two directories as the gateway lists them.
type Agent struct {
	cfg    Config
	client *http.Client

	mu     sync.Mutex
	etag   string
	cached *sounds.Manifest // the last valid manifest
	hashes map[string]hashed
}

type hashed struct {
	size     int64
	modified time.Time
	sha256   string
}

// New refuses http:// unless the host is this machine, as the token and the
// audio would travel in the clear.
func New(cfg Config, client *http.Client) (*Agent, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || !(u.Scheme == "https" || (u.Scheme == "http" && loopback(u.Hostname()))) {
		return nil, fmt.Errorf("gateway URL %q must be https://, or http:// on loopback", cfg.URL)
	}
	if cfg.Token == "" {
		return nil, errors.New("the sync token is empty")
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	if cfg.SoundsDir == "" {
		cfg.SoundsDir = defaultSoundsDir
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir
	}
	if cfg.ConfStateDir == "" {
		cfg.ConfStateDir = cfg.StateDir
	}
	if cfg.Every <= 0 {
		cfg.Every = 5 * time.Second
	}
	own := http.Client{Timeout: 5 * time.Minute}
	if client != nil {
		own = *client
	}
	// A redirect could take the token somewhere else, or over plain HTTP.
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Agent{cfg: cfg, client: &own, hashes: map[string]hashed{}}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// Run calls Once until ctx ends, waiting Every between calls.
func (a *Agent) Run(ctx context.Context) {
	for {
		if err := a.Once(ctx); err != nil && ctx.Err() == nil {
			log.Printf("sound sync: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(a.cfg.Every):
		}
	}
}

// listed is a file of the manifest and where it belongs.
type listed struct {
	sounds.File
	root  string   // one of the two configured directories
	dirs  []string // the directories between root and the file
	name  string
	track bool
}

func (f listed) diskPath() string {
	return filepath.Join(f.root, filepath.Join(f.dirs...), f.name)
}

// Once downloads what is missing or changed, writes the class file, deletes
// what is no longer listed and reports what is held. A failure with one file
// does not stop the others.
func (a *Agent) Once(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	manifest, err := a.manifest(ctx)
	if err != nil {
		return err
	}
	var files []listed
	for _, f := range manifest.Prompts {
		dir, name := path.Split(f.Path)
		files = append(files, listed{File: f, root: a.cfg.SoundsDir, dirs: []string{path.Clean(dir)}, name: name})
	}
	for _, class := range manifest.Classes {
		for _, f := range class.Files {
			files = append(files, listed{File: f, root: a.cfg.StateDir, dirs: []string{musicDir, class.Name}, name: path.Base(f.Path), track: true})
		}
	}

	var errs []error
	for _, root := range []string{a.cfg.SoundsDir, a.cfg.StateDir} {
		if err := ensureDir(root); err != nil {
			errs = append(errs, err)
		}
	}

	held := map[string]string{}
	hashes := map[string]hashed{}
	playable := map[string]bool{} // classes with at least one file on disk
	complete := true
	for _, f := range files {
		have, err := a.sync(ctx, f, hashes)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Path, err))
		}
		if have != "" {
			held[f.Path] = have
		}
		if f.track {
			playable[f.dirs[1]] = playable[f.dirs[1]] || have != ""
			complete = complete && have == f.SHA256
		}
	}
	a.hashes = hashes

	// The class file goes first, so that it never names a deleted directory.
	if err := a.writeClasses(manifest.Classes); err != nil {
		errs = append(errs, fmt.Errorf("class file: %w", err))
		complete = false
	}
	// A class none of whose tracks could be had keeps what it has.
	stranded := map[string]bool{}
	for _, class := range manifest.Classes {
		stranded[class.Name] = !playable[class.Name]
	}
	errs = append(errs, a.deleteUnlisted(files, stranded)...)

	// The gateway has Asterisk reload once per revision. Sent early, a track
	// that arrives later would never be loaded.
	report := sounds.Report{Held: held}
	if complete {
		report.MusicRevision = manifest.MusicRevision()
	}
	if err := a.report(ctx, report); err != nil {
		errs = append(errs, fmt.Errorf("report: %w", err))
	}
	return errors.Join(errs...)
}

// sync brings one file up to date and returns the hash of what is on disk, or
// "" when there is nothing usable.
func (a *Agent) sync(ctx context.Context, f listed, hashes map[string]hashed) (string, error) {
	if err := ensureDir(f.root, f.dirs...); err != nil {
		return "", err
	}
	target := f.diskPath()
	have, err := a.hash(target, hashes)
	if err != nil {
		return "", err
	}
	if have == f.SHA256 {
		return have, nil
	}
	err = place(target, func(w io.Writer) error { return a.download(ctx, f.File, w) })
	if err != nil {
		return have, err
	}
	delete(hashes, target)
	return f.SHA256, nil
}

// hash reads the file only when its size or time changed. Anything but a
// regular file counts as absent; a regular one is made readable.
func (a *Agent) hash(name string, hashes map[string]hashed) (string, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode().Perm() != 0o644 {
		if err := os.Chmod(name, 0o644); err != nil {
			return "", err
		}
	}
	known, ok := a.hashes[name]
	if !ok || known.size != info.Size() || !known.modified.Equal(info.ModTime()) {
		file, err := os.Open(name)
		if err != nil {
			return "", err
		}
		defer file.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, file); err != nil {
			return "", err
		}
		known = hashed{size: info.Size(), modified: info.ModTime(), sha256: hex.EncodeToString(sum.Sum(nil))}
	}
	hashes[name] = known
	return known.sha256, nil
}

func (a *Agent) request(ctx context.Context, method, route string, body []byte, header http.Header) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, a.cfg.URL+route, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		r.Header[name] = values
	}
	r.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	return a.client.Do(r)
}

// manifest returns the gateway's manifest, or an error. A partial or doubtful
// one is never returned, as what it leaves out gets deleted.
func (a *Agent) manifest(ctx context.Context) (sounds.Manifest, error) {
	none := sounds.Manifest{}
	header := http.Header{}
	if a.cached != nil && a.etag != "" {
		header.Set("If-None-Match", a.etag)
	}
	res, err := a.request(ctx, http.MethodGet, "/v1/sync/sounds", nil, header)
	if err != nil {
		return none, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotModified && a.cached != nil {
		return *a.cached, nil
	}
	if res.StatusCode != http.StatusOK {
		return none, fmt.Errorf("manifest: %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxManifest+1))
	if err != nil {
		return none, fmt.Errorf("manifest: %w", err)
	}
	if len(body) > maxManifest {
		return none, errors.New("manifest: too large")
	}
	var m sounds.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return none, fmt.Errorf("manifest: %w", err)
	}
	if err := check(m); err != nil {
		return none, fmt.Errorf("manifest refused: %w", err)
	}
	a.cached, a.etag = &m, res.Header.Get("ETag")
	return m, nil
}

// check allows only names this program may create, which also keeps them
// inside the two directories and harmless in the class file.
func check(m sounds.Manifest) error {
	if m.Prompts == nil || m.Classes == nil {
		return errors.New("prompts or classes missing")
	}
	checkFile := func(f sounds.File, dirName *regexp.Regexp) error {
		dir, name, ok := strings.Cut(f.Path, "/")
		if !ok || !dirName.MatchString(dir) || !soundFileName.MatchString(name) {
			return fmt.Errorf("path %q", f.Path)
		}
		if !soundIDForm.MatchString(f.ID) || !hashForm.MatchString(f.SHA256) {
			return fmt.Errorf("id or hash of %q", f.Path)
		}
		if f.Bytes <= 0 || f.Bytes > sounds.MaxUpload {
			return fmt.Errorf("size %d of %q", f.Bytes, f.Path)
		}
		return nil
	}
	for _, f := range m.Prompts {
		if err := checkFile(f, promptDirName); err != nil {
			return err
		}
	}
	for _, class := range m.Classes {
		if !className.MatchString(class.Name) {
			return fmt.Errorf("class %q", class.Name)
		}
		// The gateway lists no class without tracks, and taking one would
		// delete the class's music.
		if len(class.Files) == 0 {
			return fmt.Errorf("class %q has no files", class.Name)
		}
		for _, f := range class.Files {
			if err := checkFile(f, className); err != nil {
				return err
			}
			if !strings.HasPrefix(f.Path, class.Name+"/") {
				return fmt.Errorf("%q is not in class %q", f.Path, class.Name)
			}
		}
	}
	return nil
}

// download writes a sound to w and fails unless it has the listed hash.
func (a *Agent) download(ctx context.Context, f sounds.File, w io.Writer) error {
	res, err := a.request(ctx, http.MethodGet, "/v1/sync/sounds/"+url.PathEscape(f.ID), nil, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download: %s", res.Status)
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, sum), io.LimitReader(res.Body, int64(f.Bytes)+1))
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if n > int64(f.Bytes) {
		return fmt.Errorf("download: longer than the listed %d bytes", f.Bytes)
	}
	if hex.EncodeToString(sum.Sum(nil)) != f.SHA256 {
		return errors.New("download: wrong hash")
	}
	return nil
}

// hasSounds says whether a class's directory holds sound files. When it cannot
// be read the answer is yes, so that the class is not dropped.
func (a *Agent) hasSounds(class string) bool {
	dir := filepath.Join(a.cfg.StateDir, musicDir)
	for _, d := range []string{dir, filepath.Join(dir, class)} {
		if info, err := os.Lstat(d); errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
			return false
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, class))
	for _, e := range entries {
		if e.Type().IsRegular() && soundFileName.MatchString(e.Name()) {
			return true
		}
	}
	return err != nil && !errors.Is(err, fs.ErrNotExist)
}

// writeClasses gives a section to every listed class with something to play,
// which may be its previous tracks.
func (a *Agent) writeClasses(classes []sounds.Class) error {
	var conf bytes.Buffer
	for _, class := range classes {
		if a.hasSounds(class.Name) {
			fmt.Fprintf(&conf, "[%s]\nmode=files\ndirectory=%s\n", class.Name, filepath.Join(a.cfg.ConfStateDir, musicDir, class.Name))
		}
	}
	target := filepath.Join(a.cfg.StateDir, classFile)
	if info, err := os.Lstat(target); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o644 {
		if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, conf.Bytes()) {
			return nil
		}
	}
	return place(target, func(w io.Writer) error {
		_, err := w.Write(conf.Bytes())
		return err
	})
}

// place fills a temporary file next to target and renames it over target, so
// that target is always whole. A symlink at target is replaced, not followed.
func place(target string, fill func(io.Writer) error) error {
	file, err := os.CreateTemp(filepath.Dir(target), tempPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) // gone already after the rename
	defer file.Close()
	if err := fill(file); err != nil {
		return err
	}
	// CreateTemp makes it private, and the umask may be too.
	if err := file.Chmod(0o644); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), target)
}

// ensureDir creates root and the directories under it, readable by Asterisk
// whatever the umask. Below root a symlink is refused; root itself may be one.
func ensureDir(root string, dirs ...string) error {
	if err := mkdirAll(root); err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	current := root
	for i := 0; ; i++ {
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", current)
		}
		if info.Mode().Perm()&0o755 != 0o755 {
			if err := os.Chmod(current, info.Mode()|0o755); err != nil {
				return err
			}
		}
		if i == len(dirs) {
			return nil
		}
		current = filepath.Join(current, dirs[i])
		if err := mkdirAll(current); err != nil {
			return err
		}
		if info, err = os.Lstat(current); err != nil {
			return err
		}
	}
}

// mkdirAll is os.MkdirAll with the mode of what it creates not left to the
// umask.
func mkdirAll(dir string) error {
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := mkdirAll(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	return os.Chmod(dir, 0o755)
}

// deleteUnlisted removes temporary files and sounds the manifest no longer
// lists. Other files stay, and symlinked directories are not entered, nor are
// those of the spared classes.
func (a *Agent) deleteUnlisted(files []listed, spared map[string]bool) []error {
	keep := map[string]bool{}
	for _, f := range files {
		keep[f.diskPath()] = true
	}
	var errs []error
	read := func(dir string) []os.DirEntry {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		return entries
	}
	// clean deletes in dir, and soundFiles says whether sounds belong there.
	clean := func(dir string, soundFiles bool) {
		for _, e := range read(dir) {
			name := filepath.Join(dir, e.Name())
			ours := strings.HasPrefix(e.Name(), tempPrefix) || (soundFiles && soundFileName.MatchString(e.Name()))
			if ours && !e.IsDir() && !keep[name] {
				if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
					errs = append(errs, err)
				}
			}
		}
	}
	// cleanEach does so in the real directories of dir with matching names.
	cleanEach := func(dir string, names *regexp.Regexp) {
		for _, e := range read(dir) {
			if e.IsDir() && names.MatchString(e.Name()) && !spared[e.Name()] {
				clean(filepath.Join(dir, e.Name()), true)
			}
		}
	}
	clean(a.cfg.SoundsDir, false)
	cleanEach(a.cfg.SoundsDir, promptDirName)
	clean(a.cfg.StateDir, false)
	music := filepath.Join(a.cfg.StateDir, musicDir)
	if info, err := os.Lstat(music); err == nil && info.IsDir() {
		clean(music, false)
		cleanEach(music, className)
	}
	return errs
}

func (a *Agent) report(ctx context.Context, report sounds.Report) error {
	body, err := json.Marshal(report)
	if err != nil {
		return err
	}
	res, err := a.request(ctx, http.MethodPost, "/v1/sync/sounds/report", body, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return errors.New(res.Status)
	}
	return nil
}
