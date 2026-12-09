package extensions

import "testing"

func TestNormalizeDialNumber(t *testing.T) {
	got, err := NormalizeDialNumber(" (8000) ")
	if err != nil || got != "8000" {
		t.Fatalf("normalized=%q err=%v", got, err)
	}
	got, err = NormalizeDialNumber("+34 600-000-000")
	if err != nil || got != "+34600000000" {
		t.Fatalf("normalized=%q err=%v", got, err)
	}
	if _, err := NormalizeDialNumber("12a"); err == nil {
		t.Fatal("letters must be rejected")
	}
	if _, err := NormalizeDialNumber("1"); err == nil {
		t.Fatal("a single digit must be rejected")
	}
}

func TestCallRecordVocabulary(t *testing.T) {
	if !ValidCallDirection("incoming") || !ValidCallDirection("outgoing") || ValidCallDirection("transfer") {
		t.Fatal("direction vocabulary drifted")
	}
	for _, value := range []string{"answered", "missed", "cancelled", "failed"} {
		if !ValidCallDisposition(value) {
			t.Fatalf("disposition %q should be accepted", value)
		}
	}
	if ValidCallDisposition("busy") {
		t.Fatal("unknown disposition should be rejected")
	}
}
