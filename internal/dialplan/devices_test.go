package dialplan

import (
	"reflect"
	"testing"
)

func TestExpandingADialSurvivesImport(t *testing.T) {
	const id = "echopbx_t002_2001"
	for _, c := range []struct {
		softphone, external bool
		timeout             int
		app, data           string
	}{
		{true, false, 30, "Dial", "PJSIP/" + id},
		{true, true, 30, "Dial", "PJSIP/" + id + "&PJSIP/" + id + "_sip"},
		{false, true, 20, "Dial", "PJSIP/" + id + "_sip,20"},
		{false, false, 30, "NoOp", "echopbx-off," + id},
		{false, false, 20, "NoOp", "echopbx-off," + id + ",20"},
	} {
		steps := []Step{{Kind: "dial", EndpointID: id, Timeout: c.timeout}, {Kind: "noop", Text: "after"}}
		apps, err := Compile(Route{Context: "echopbx-internal", Extension: "2001", Steps: steps})
		if err != nil {
			t.Fatal(err)
		}
		expanded, err := Expand(apps, func(got string) (bool, bool, error) {
			if got != id {
				t.Errorf("asked about %q", got)
			}
			return c.softphone, c.external, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if expanded[0].App != c.app || expanded[0].AppData != c.data {
			t.Errorf("%v/%v: published %s(%s)", c.softphone, c.external, expanded[0].App, expanded[0].AppData)
		}
		back, err := Import(expanded)
		if err != nil || !reflect.DeepEqual(back, steps) {
			t.Errorf("%v/%v: imported %#v %v", c.softphone, c.external, back, err)
		}
	}
}

func TestImportRefusesRingingUnrelatedTargetsTogether(t *testing.T) {
	for _, data := range []string{
		"PJSIP/echopbx_2001&PJSIP/echopbx_2002",
		"PJSIP/echopbx_2001&PJSIP/echopbx_2001",
		"PJSIP/echopbx_2001&PJSIP/echopbx_2002_sip",
		"PJSIP/echopbx_2001&SIP/echopbx_2001_sip",
		"PJSIP/echopbx_2001_sip_sip",
	} {
		if _, err := Import([]Application{{Priority: 1, App: "Dial", AppData: data}}); err == nil {
			t.Errorf("imported %q", data)
		}
	}
}
