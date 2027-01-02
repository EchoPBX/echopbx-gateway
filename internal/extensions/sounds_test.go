package extensions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
)

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (d *testDB) otherTenant() string {
	d.t.Helper()
	beta, err := d.repo.CreateTenant(context.Background(), "Beta")
	if err != nil {
		d.t.Fatal(err)
	}
	return beta.ID
}

func TestSoundsAreStoredPerTenant(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.otherTenant()

	data := []byte("first audio")
	added, err := d.repo.AddSound(ctx, a, Sound{Name: "Welcome", Kind: "prompt", Millis: 1500}, data)
	if err != nil {
		t.Fatal(err)
	}
	if added.ID == "" || added.Name != "Welcome" || added.Kind != "prompt" || added.CollectionID != "" ||
		added.SHA256 != hashOf(data) || added.Bytes != len(data) || added.Millis != 1500 || added.TenantNumber != 1 {
		t.Fatalf("added = %+v", added)
	}
	list, err := d.repo.ListSounds(ctx, a)
	if err != nil || len(list) != 1 || list[0] != added {
		t.Fatalf("listed = %+v, err %v", list, err)
	}
	if other, err := d.repo.ListSounds(ctx, b); err != nil || other == nil || len(other) != 0 {
		t.Fatalf("other tenant lists = %#v, err %v", other, err)
	}

	collection, err := d.repo.SaveCollection(ctx, a, Collection{Name: "Hold"})
	if err != nil {
		t.Fatal(err)
	}

	// Another tenant can do nothing with them.
	for _, id := range []string{added.ID, "not-a-uuid"} {
		if _, err := d.repo.SoundData(ctx, b, id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("get %q: %v", id, err)
		}
		if _, err := d.repo.ReplaceSound(ctx, b, id, []byte("x"), 1); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("replace %q: %v", id, err)
		}
		if _, err := d.repo.RenameSound(ctx, b, id, "Theirs"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("rename %q: %v", id, err)
		}
		if err := d.repo.DeleteSound(ctx, b, id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("delete %q: %v", id, err)
		}
	}
	for _, id := range []string{collection.ID, "not-a-uuid"} {
		if _, err := d.repo.AddSound(ctx, b, Sound{Name: "Track", Kind: "music", CollectionID: id}, []byte("x")); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("add track to %q: %v", id, err)
		}
	}
	if _, err := d.repo.AddSound(ctx, a, Sound{Name: "Taken", Kind: "music", CollectionID: collection.ID}, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.repo.AddSound(ctx, b, Sound{Name: "Taken", Kind: "music", CollectionID: collection.ID}, []byte("x")); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("add a taken name to a foreign collection: %v", err)
	}
	if err := d.repo.DeleteCollection(ctx, a, collection.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := d.repo.SoundData(ctx, a, added.ID); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("data = %q, err %v", got, err)
	}

	newData := []byte("second, longer audio")
	replaced, err := d.repo.ReplaceSound(ctx, a, added.ID, newData, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.ID != added.ID || replaced.SHA256 != hashOf(newData) || replaced.Bytes != len(newData) || replaced.Millis != 2000 || replaced.Name != "Welcome" {
		t.Fatalf("replaced = %+v", replaced)
	}
	if got, _ := d.repo.SoundData(ctx, a, added.ID); !bytes.Equal(got, newData) {
		t.Fatalf("data after replace = %q", got)
	}
	renamed, err := d.repo.RenameSound(ctx, a, added.ID, "Greeting")
	if err != nil || renamed.Name != "Greeting" || renamed.ID != added.ID || renamed.SHA256 != replaced.SHA256 {
		t.Fatalf("renamed = %+v, err %v", renamed, err)
	}
	if err := d.repo.DeleteSound(ctx, a, added.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := d.repo.ListSounds(ctx, a); len(list) != 0 {
		t.Fatalf("after delete = %+v", list)
	}
}

func TestSoundCollections(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.otherTenant()

	saved, err := d.repo.SaveCollection(ctx, a, Collection{Name: "Hold"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID == "" || saved.Key == 0 || saved.Name != "Hold" || saved.Tracks != 0 || saved.TenantNumber != 1 {
		t.Fatalf("saved = %+v", saved)
	}
	track, err := d.repo.AddSound(ctx, a, Sound{Name: "Song", Kind: "music", CollectionID: saved.ID}, []byte("la"))
	if err != nil || track.CollectionID != saved.ID || track.Kind != "music" {
		t.Fatalf("track = %+v, err %v", track, err)
	}
	renamed, err := d.repo.SaveCollection(ctx, a, Collection{ID: saved.ID, Name: "Jazz"})
	if err != nil || renamed.Name != "Jazz" || renamed.Key != saved.Key || renamed.Tracks != 1 {
		t.Fatalf("renamed = %+v, err %v", renamed, err)
	}
	list, err := d.repo.ListCollections(ctx, a)
	if err != nil || len(list) != 1 || list[0] != renamed {
		t.Fatalf("listed = %+v, err %v", list, err)
	}
	if other, err := d.repo.ListCollections(ctx, b); err != nil || other == nil || len(other) != 0 {
		t.Fatalf("other tenant lists = %#v, err %v", other, err)
	}
	for _, id := range []string{saved.ID, "not-a-uuid"} {
		if _, err := d.repo.SaveCollection(ctx, b, Collection{ID: id, Name: "Mine"}); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("rename %q: %v", id, err)
		}
		if err := d.repo.DeleteCollection(ctx, b, id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("delete %q: %v", id, err)
		}
	}
	if err := d.repo.DeleteCollection(ctx, a, saved.ID); err != nil {
		t.Fatal(err)
	}
	if got := d.value(`SELECT count(*)::text FROM sounds`); got != "0" {
		t.Errorf("tracks left after the collection: %s", got)
	}
}

func TestSoundQuota(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.otherTenant()
	seeded := d.value(`INSERT INTO sounds(tenant_id,name,kind,data,sha256,bytes,millis) VALUES($1,'Big','prompt','','x',$2,1) RETURNING id::text`, a, sounds.TenantQuota-10)

	fits, err := d.repo.AddSound(ctx, a, Sound{Name: "Fits", Kind: "prompt"}, make([]byte, 6))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.repo.AddSound(ctx, a, Sound{Name: "Crosses", Kind: "prompt"}, make([]byte, 5)); !errors.Is(err, ErrSoundQuota) {
		t.Fatalf("add over quota: %v", err)
	}
	// A replacement counts instead of the old file, not on top of it.
	if _, err := d.repo.ReplaceSound(ctx, a, fits.ID, make([]byte, 10), 1); err != nil {
		t.Fatalf("replace up to the quota: %v", err)
	}
	if _, err := d.repo.ReplaceSound(ctx, a, fits.ID, make([]byte, 11), 1); !errors.Is(err, ErrSoundQuota) {
		t.Fatalf("replace over quota: %v", err)
	}
	if got := d.value(`SELECT bytes::text FROM sounds WHERE id=$1`, fits.ID); got != "10" {
		t.Errorf("stored bytes after refusal: %s", got)
	}
	if _, err := d.repo.AddSound(ctx, b, Sound{Name: "Theirs", Kind: "prompt"}, make([]byte, 100)); err != nil {
		t.Fatalf("another tenant has its own quota: %v", err)
	}
	if err := d.repo.DeleteSound(ctx, a, seeded); err != nil {
		t.Fatal(err)
	}
}

func TestSoundUsersAreThoseOfTheTenant(t *testing.T) {
	d := newTestDB(t).migrate()
	ctx := context.Background()
	a := d.defaultTenantID()
	b := d.otherTenant()
	const ref = "echopbx/t001/abc"
	for _, seed := range []struct{ tenant, flow, number, context, extension string }{
		{a, "Sales", "600", "echopbx-internal", "200"},
		{b, "Theirs", "601", "echopbx-t002-internal", "201"},
	} {
		mustExec(t, d.migrator, `INSERT INTO call_flows(tenant_id,name,number,graph) VALUES($1,$2,$3,jsonb_build_object('sound',$4::text))`, seed.tenant, seed.flow, seed.number, ref)
		if _, err := d.repo.SaveDialplanRoute(ctx, seed.tenant, dialplan.Route{Context: seed.context, Extension: seed.extension, Steps: []dialplan.Step{{Kind: "playback", Media: ref}}}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.repo.SoundUsers(ctx, a, ref)
	if want := []string{"flow Sales", "route 200"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("users = %v, err %v, want %v", got, err, want)
	}
}
