package sounds

import "testing"

func TestMusicRevisionChangesWithATrack(t *testing.T) {
	base := func(sha string) Manifest {
		return Manifest{Classes: []Class{{
			Name:  ClassName(1, 1),
			Files: []File{{ID: "a", Path: "echopbx-t001-m1/a.wav16", SHA256: sha, Bytes: 10}},
		}}}
	}
	a := base("aaaa")
	if a.MusicRevision() != base("aaaa").MusicRevision() {
		t.Error("same classes must give same revision")
	}
	if a.MusicRevision() == base("bbbb").MusicRevision() {
		t.Error("changing one track must change the revision")
	}
	if len(a.MusicRevision()) != 64 {
		t.Errorf("revision should be 64 hex chars, got %d", len(a.MusicRevision()))
	}
}
