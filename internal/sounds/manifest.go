package sounds

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// File is one audio file in the sound tree.
type File struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

// Class is a music-on-hold class and its tracks.
type Class struct {
	Name  string `json:"name"`
	Files []File `json:"files"`
}

// Manifest describes the sound tree the gateway expects on disk.
type Manifest struct {
	Prompts []File  `json:"prompts"`
	Classes []Class `json:"classes"`
}

// MusicRevision returns the hex SHA-256 of the JSON encoding of Classes.
// It changes whenever any music track or class changes.
func (m Manifest) MusicRevision() string {
	b, _ := json.Marshal(m.Classes)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Report is what a sync run reports back: files it holds (path -> sha256)
// and the music revision it applied.
type Report struct {
	Held          map[string]string `json:"held"`
	MusicRevision string            `json:"musicRevision"`
}
