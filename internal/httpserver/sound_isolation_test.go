package httpserver

import (
	"strings"
	"testing"
)

func playGraph(sound string) string {
	return `{"nodes":[{"id":"start","type":"start","x":0,"y":0},{"id":"p","type":"play","x":0,"y":1,"sound":"` + sound + `"}],"edges":[{"from":"start","out":"next","to":"p"}]}`
}

func playRoute(sound string) string {
	return `{"steps":[{"kind":"playback","media":"` + sound + `"}]}`
}

func musicBody(name, number, music string) string {
	return `{"name":"` + name + `","number":"` + number + `","music":"` + music + `"}`
}

func (w *contextWorld) addTrack(who person, tenantID, collectionID, name string) soundView {
	w.t.Helper()
	return decodeBody[soundView](w, w.want(201, who, "POST", soundsURL(name, "music", collectionID), tenantID, testWAV(16000)))
}

func TestAnotherTenantsSoundIsRefused(t *testing.T) {
	w := queueWorld(t)
	prompt := w.addSound(w.alice, w.a, "Welcome")
	hold := w.addCollection(w.alice, w.a, "Hold")
	w.addTrack(w.alice, w.a, hold.ID, "Song")

	const route = "/v1/dialplan/echopbx-t002-internal/9"
	for _, name := range []string{prompt.Ref, strings.ToUpper(prompt.Ref), "echopbx/t002/nothing"} {
		w.want(400, w.bob, "POST", "/v1/call-flows", w.b, flowBody("Sales", "600", playGraph(name)))
		w.want(400, w.bob, "PUT", route, w.b, playRoute(name))
	}
	// A block that plays nothing cannot smuggle it in either.
	stray := `{"nodes":[{"id":"start","type":"start","x":0,"y":0},{"id":"h","type":"hangup","x":0,"y":1,"sound":"` + prompt.Ref + `"}],"edges":[]}`
	w.want(400, w.bob, "POST", "/v1/call-flows", w.b, flowBody("Sales", "600", stray))
	w.want(400, w.bob, "PUT", route, w.b, playRoute("custom/../"+prompt.Ref))
	// Asterisk finds a class whatever its case.
	for _, class := range []string{hold.Class, strings.ToUpper(hold.Class), "EchoPBX" + strings.TrimPrefix(hold.Class, "echopbx")} {
		w.want(400, w.bob, "POST", "/v1/queues", w.b, musicBody("Support", "600", class))
	}
	if got := w.value(`SELECT (SELECT count(*) FROM call_flows)+(SELECT count(*) FROM queues)+(SELECT count(*) FROM dialplan_steps WHERE kind='playback')`); got != "0" {
		t.Errorf("something was stored: %s", got)
	}

	// The owner uses all of it.
	w.want(201, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Sales", "600", playGraph(prompt.Ref)))
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, playRoute(prompt.Ref))
	w.want(201, w.alice, "POST", "/v1/queues", w.a, musicBody("Support", "601", hold.Class))
}

func TestTypedAsteriskNamesStillSave(t *testing.T) {
	w := queueWorld(t)
	w.want(201, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Bye", "600", playGraph("vm-goodbye")))
	w.want(201, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Ask", "601", playGraph("custom/ask-last-four")))
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, playRoute("vm-goodbye"))
	w.want(201, w.alice, "POST", "/v1/queues", w.a, musicBody("Support", "602", "default"))
	w.want(201, w.alice, "POST", "/v1/queues", w.a, musicBody("Billing", "603", "custom-hold"))
}

func TestDeletedSoundIsNamedOnSave(t *testing.T) {
	w := queueWorld(t)
	prompt := w.addSound(w.alice, w.a, "Welcome")
	w.want(204, w.alice, "DELETE", "/v1/sounds/"+prompt.ID, w.a, "")
	for _, got := range []string{
		w.want(400, w.alice, "POST", "/v1/call-flows", w.a, flowBody("Sales", "600", playGraph(prompt.Ref))),
		w.want(400, w.alice, "PUT", "/v1/dialplan/echopbx-internal/9", w.a, playRoute(prompt.Ref)),
	} {
		if !strings.Contains(got, prompt.Ref) {
			t.Errorf("the sound is not named: %q", got)
		}
	}
}

func TestDeleteRefusedWhileUsed(t *testing.T) {
	w := queueWorld(t)
	prompt := w.addSound(w.alice, w.a, "Welcome")
	hold := w.addCollection(w.alice, w.a, "Hold")
	track := w.addTrack(w.alice, w.a, hold.ID, "Song")

	used := func(target, user string) {
		t.Helper()
		if got := w.want(409, w.alice, "DELETE", target, w.a, ""); !strings.Contains(got, user) {
			t.Errorf("DELETE %s does not name %q: %q", target, user, got)
		}
	}
	promptURL := "/v1/sounds/" + prompt.ID

	flow := w.addFlow(w.a, "Sales", "600", playGraph(prompt.Ref))
	used(promptURL, "flow Sales")
	w.want(200, w.alice, "PUT", "/v1/dialplan/echopbx-internal/200", w.a, playRoute(prompt.Ref))
	used(promptURL, "route 200")
	w.want(204, w.alice, "DELETE", "/v1/call-flows/"+flow.ID, w.a, "")
	used(promptURL, "route 200")
	// Another way to write the ID does not get past the check.
	w.want(404, w.alice, "DELETE", "/v1/sounds/"+strings.ReplaceAll(prompt.ID, "-", ""), w.a, "")
	used("/v1/sounds/"+strings.ToUpper(prompt.ID), "route 200")
	w.want(204, w.alice, "DELETE", "/v1/dialplan/echopbx-internal/200", w.a, "")
	w.want(204, w.alice, "DELETE", promptURL, w.a, "")

	collectionURL, trackURL := "/v1/music/"+hold.ID, "/v1/sounds/"+track.ID
	q := w.addQueue(w.alice, w.a, "Support", "601")
	w.want(200, w.alice, "PUT", "/v1/queues/"+q.ID, w.a, `{"music":"`+hold.Class+`"}`)
	used(collectionURL, "queue Support")
	used(trackURL, "queue Support")
	// Any other track of it may go.
	second := w.addTrack(w.alice, w.a, hold.ID, "Other")
	w.want(204, w.alice, "DELETE", "/v1/sounds/"+second.ID, w.a, "")
	w.want(200, w.alice, "PUT", "/v1/queues/"+q.ID, w.a, `{"music":"default"}`)

	w.exec(`INSERT INTO tenant_hold_music(tenant_id,collection_id) VALUES($1,$2)`, w.a, hold.ID)
	used(collectionURL, "phone hold music")
	used(trackURL, "phone hold music")
	w.want(404, w.alice, "DELETE", "/v1/music/"+strings.ReplaceAll(hold.ID, "-", ""), w.a, "")
	w.exec(`DELETE FROM tenant_hold_music`)

	w.want(204, w.alice, "DELETE", trackURL, w.a, "")
	w.want(204, w.alice, "DELETE", collectionURL, w.a, "")
}

func TestEmptyCollectionCannotBeChosen(t *testing.T) {
	w := queueWorld(t)
	empty := w.addCollection(w.alice, w.a, "Empty")
	got := w.want(400, w.alice, "POST", "/v1/queues", w.a, musicBody("Support", "600", empty.Class))
	if !strings.Contains(got, empty.Class) {
		t.Errorf("the class is not named: %q", got)
	}
	// An unused one can be deleted.
	w.want(204, w.alice, "DELETE", "/v1/music/"+empty.ID, w.a, "")
}

func TestAnImportedRoutePlayingAnotherTenantsSoundIsNotAdopted(t *testing.T) {
	w := queueWorld(t)
	theirs := w.addSound(w.bob, w.b, "Theirs")
	if _, err := w.rt.Migrator.Exec(`INSERT INTO extensions(context,exten,priority,app,appdata) VALUES('echopbx-internal','77',1,'Playback',$1),('echopbx-internal','78',1,'Playback','vm-goodbye')`, theirs.Ref); err != nil {
		t.Fatal(err)
	}
	w.want(200, w.alice, "GET", "/v1/dialplan", w.a, "")
	if got := w.value(`SELECT string_agg(extension,',' ORDER BY extension) FROM dialplan_routes WHERE extension IN ('77','78')`); got != "78" {
		t.Errorf("adopted: %s", got)
	}
}
