package httpserver

import (
	"strings"
	"testing"
)

// phoneClasses lists each PJSIP endpoint with its hold music: "-" for none, and
// "none" when Asterisk has no such endpoint.
func (w *contextWorld) phoneClasses(ids ...string) string {
	w.t.Helper()
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, w.asterisk(`SELECT coalesce((SELECT id||' '||coalesce(moh_suggest,'-') FROM ps_endpoints WHERE id='`+id+`'),'`+id+` none')`))
	}
	return strings.Join(parts, ",")
}

func TestHoldMusicIsPublishedToEveryPhoneOfTheTenant(t *testing.T) {
	w := queueWorld(t)
	a := w.extensionOf(w.a, "2001")
	w.devices(w.alice, w.a, a, `{"externalSipEnabled":true}`)
	// An outside line is a managed endpoint too, and a vendor's endpoint is not
	// EchoPBX's at all. Neither may take the hold music of a phone.
	if _, err := w.rt.Migrator.Exec(`INSERT INTO ps_endpoints (id, set_var, moh_suggest) VALUES ('8000000001','ECHOPBX_MANAGED=yes','keep-line'), ('vendor_phone',NULL,'keep-vendor')`); err != nil {
		t.Fatal(err)
	}
	outside := "8000000001 keep-line,vendor_phone keep-vendor,echopbx_t002_2001 -,echopbx_t002_2001_sip none"
	hold := w.addCollection(w.alice, w.a, "Hold")
	w.addTrack(w.alice, w.a, hold.ID, "Song")
	jazz := w.addCollection(w.alice, w.a, "Jazz")
	w.addTrack(w.alice, w.a, jazz.ID, "Riff")
	if got := w.want(200, w.alice, "GET", "/v1/music", w.a, ""); !strings.Contains(got, `"holdMusic":""`) {
		t.Fatalf("no hold music yet: %s", got)
	}

	// The hold route is not a collection ID: a static path wins over {collectionID}.
	w.want(400, w.alice, "PUT", "/v1/music/hold", w.a, `{"name":"Renamed"}`)
	w.want(204, w.alice, "PUT", "/v1/music/hold", w.a, `{"collectionId":"`+hold.ID+`"}`)
	if got := w.want(200, w.alice, "GET", "/v1/music", w.a, ""); !strings.Contains(got, `"holdMusic":"`+hold.ID+`"`) {
		t.Errorf("chosen: %s", got)
	}
	endpoints := []string{"echopbx_2001", "echopbx_2001_sip"}
	if got := w.phoneClasses(append(endpoints, "echopbx_t002_2001", "echopbx_t002_2001_sip")...); got != "echopbx_2001 "+hold.Class+",echopbx_2001_sip "+hold.Class+",echopbx_t002_2001 -,echopbx_t002_2001_sip none" {
		t.Errorf("phones: %s", got)
	}
	if got := w.phoneClasses("8000000001", "vendor_phone", "echopbx_t002_2001", "echopbx_t002_2001_sip"); got != outside {
		t.Errorf("outside endpoints changed on choice: %s", got)
	}
	if got := w.want(409, w.alice, "DELETE", "/v1/music/"+hold.ID, w.a, ""); !strings.Contains(got, "phone hold music") {
		t.Errorf("deleting the hold music: %s", got)
	}
	// A phone added later starts with the chosen music too.
	w.create(w.alice, w.a, "2002")
	if got := w.phoneClasses("echopbx_2002"); got != "echopbx_2002 "+hold.Class {
		t.Errorf("new phone: %s", got)
	}

	// Changing the choice moves both devices of each extension, and nothing else.
	w.want(204, w.alice, "PUT", "/v1/music/hold", w.a, `{"collectionId":"`+jazz.ID+`"}`)
	if got := w.phoneClasses("echopbx_2001", "echopbx_2001_sip", "echopbx_2002"); got != "echopbx_2001 "+jazz.Class+",echopbx_2001_sip "+jazz.Class+",echopbx_2002 "+jazz.Class {
		t.Errorf("changed: %s", got)
	}
	if got := w.phoneClasses("8000000001", "vendor_phone", "echopbx_t002_2001", "echopbx_t002_2001_sip"); got != outside {
		t.Errorf("outside endpoints changed on change: %s", got)
	}
	w.want(204, w.alice, "PUT", "/v1/music/hold", w.a, `{"collectionId":""}`)
	if got := w.phoneClasses("echopbx_2001", "echopbx_2001_sip"); got != "echopbx_2001 -,echopbx_2001_sip -" {
		t.Errorf("cleared: %s", got)
	}
	if got := w.phoneClasses("8000000001", "vendor_phone", "echopbx_t002_2001", "echopbx_t002_2001_sip"); got != outside {
		t.Errorf("outside endpoints changed on clear: %s", got)
	}
	if got := w.want(200, w.alice, "GET", "/v1/music", w.a, ""); !strings.Contains(got, `"holdMusic":""`) {
		t.Errorf("cleared list: %s", got)
	}
	if got := w.value(`SELECT count(*)::text FROM tenant_hold_music`); got != "0" {
		t.Errorf("stored rows: %s", got)
	}

	// Ordinary collection changes still reach the collection route.
	renamed := decodeBody[collectionView](w, w.want(200, w.alice, "PUT", "/v1/music/"+hold.ID, w.a, `{"name":"Calm"}`))
	if renamed.Name != "Calm" {
		t.Errorf("renamed: %+v", renamed)
	}
}

func TestHoldMusicRefusesOthersAndEmptyCollections(t *testing.T) {
	w := queueWorld(t)
	empty := w.addCollection(w.alice, w.a, "Empty")
	theirs := w.addCollection(w.bob, w.b, "Theirs")
	w.addTrack(w.bob, w.b, theirs.ID, "Song")
	agent := w.person("agent@example.test", w.a, "agent")

	for _, body := range []string{
		`{"collectionId":"` + theirs.ID + `"}`,
		`{"collectionId":"` + empty.ID + `"}`,
		`{"collectionId":"nope"}`,
		`{"collectionId":"` + strings.ToUpper(theirs.ID) + `"}`,
		`{"collectionId":"","name":"x"}`,
		`nope`,
	} {
		w.want(400, w.alice, "PUT", "/v1/music/hold", w.a, body)
	}
	w.want(403, agent, "PUT", "/v1/music/hold", w.a, `{"collectionId":""}`)
	if got := w.from("https://evil.example", w.alice, "PUT", "/v1/music/hold", w.a, `{"collectionId":""}`); got.Code != 403 {
		t.Errorf("foreign origin: %d", got.Code)
	}
	if got := w.value(`SELECT count(*)::text FROM tenant_hold_music`); got != "0" {
		t.Errorf("stored rows: %s", got)
	}
	if got := w.phoneClasses("echopbx_2001"); got != "echopbx_2001 -" {
		t.Errorf("phone: %s", got)
	}
}

func TestHoldMusicSavedEvenWhenAsteriskRefuses(t *testing.T) {
	w := queueWorld(t)
	w.devices(w.alice, w.a, w.extensionOf(w.a, "2001"), `{"externalSipEnabled":true}`)
	hold := w.addCollection(w.alice, w.a, "Hold")
	w.addTrack(w.alice, w.a, hold.ID, "Song")

	if _, err := w.rt.Migrator.Exec(`REVOKE UPDATE ON ps_endpoints FROM echopbx_app`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = w.rt.Migrator.Exec(`GRANT UPDATE ON ps_endpoints TO echopbx_app`)
	})
	got := w.want(502, w.alice, "PUT", "/v1/music/hold", w.a, `{"collectionId":"`+hold.ID+`"}`)
	if !strings.Contains(got, "saved, but Asterisk could not be updated; choose it again to retry") {
		t.Errorf("message: %s", got)
	}
	if saved := w.value(`SELECT collection_id::text FROM tenant_hold_music`); saved != hold.ID {
		t.Errorf("not saved: %s", saved)
	}

	if _, err := w.rt.Migrator.Exec(`GRANT UPDATE ON ps_endpoints TO echopbx_app`); err != nil {
		t.Fatal(err)
	}
	w.want(204, w.alice, "PUT", "/v1/music/hold", w.a, `{"collectionId":"`+hold.ID+`"}`)
	if got := w.phoneClasses("echopbx_2001", "echopbx_2001_sip"); got != "echopbx_2001 "+hold.Class+",echopbx_2001_sip "+hold.Class {
		t.Errorf("retried: %s", got)
	}
}
