package dialplan

import (
	"errors"
	"strings"
	"testing"
)

func TestCompilePublishesADefaultRingWithoutATimeoutArgument(t *testing.T) {
	apps, err := Compile(Route{
		Context: "echopbx-internal", Extension: "1001", Name: "Desk",
		Steps: []Step{{Kind: "dial", EndpointID: "echopbx_1001", Timeout: 30}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].Priority != 1 || apps[0].App != "Dial" || apps[0].AppData != "PJSIP/echopbx_1001" {
		t.Fatalf("compiled %#v", apps)
	}
}

func TestCompilePublishesABranchAndACustomRingTime(t *testing.T) {
	apps, err := Compile(Route{
		Context: "echopbx-internal", Extension: "_9X.", Name: "Outside",
		Steps: []Step{
			{Kind: "answer"},
			{Kind: "dial", EndpointID: "echopbx_1001", Timeout: 15},
			{Kind: "goto", Context: "echopbx-internal", Extension: "100", TargetStep: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if apps[1].AppData != "PJSIP/echopbx_1001,15" || apps[2].App != "Goto" || apps[2].AppData != "echopbx-internal,100,1" {
		t.Fatalf("compiled %#v", apps)
	}
}

func TestValidateRejectsAJumpToTheSameStepAndAForeignContext(t *testing.T) {
	route := Route{Context: "from-internal", Extension: "100", Steps: []Step{{Kind: "hangup"}}}
	err := Validate(route, nil)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "echopbx-") {
		t.Fatalf("context error=%v", err)
	}
	route.Context = "echopbx-internal"
	route.Steps = []Step{{Kind: "goto", Context: "echopbx-internal", Extension: "100", TargetStep: 1}}
	err = Validate(route, nil)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("self jump error=%v", err)
	}
}

func TestValidateChecksThatARingTargetExists(t *testing.T) {
	route := Route{Context: "echopbx-internal", Extension: "100", Steps: []Step{{Kind: "dial", EndpointID: "echopbx_1001"}}}
	err := Validate(route, &References{EndpointExists: func(string) (bool, error) { return false, nil }})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "does not have") {
		t.Fatalf("missing endpoint error=%v", err)
	}
	err = Validate(route, &References{EndpointExists: func(string) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
}

func TestImportRoundTripsAGeneratedExtensionRoute(t *testing.T) {
	steps, err := Import([]Application{{Priority: 1, App: "Dial", AppData: "PJSIP/echopbx_1001"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Kind != "dial" || steps[0].EndpointID != "echopbx_1001" || steps[0].Timeout != 30 {
		t.Fatalf("imported %#v", steps)
	}
	apps, err := Compile(Route{Context: "echopbx-internal", Extension: "1001", Steps: steps})
	if err != nil {
		t.Fatal(err)
	}
	if apps[0].AppData != "PJSIP/echopbx_1001" {
		t.Fatalf("round trip %#v", apps)
	}
}

func TestImportKeepsAGotoIntoTheStaticDialplan(t *testing.T) {
	steps, err := Import([]Application{{Priority: 1, App: "Goto", AppData: "internal,8000,1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Kind != "goto" || steps[0].Context != "internal" || steps[0].Extension != "8000" || steps[0].TargetStep != 1 {
		t.Fatalf("imported %#v", steps)
	}
	route := Route{Context: "echopbx-internal", Extension: "8000", Steps: steps}
	apps, err := Compile(route)
	if err != nil {
		t.Fatal(err)
	}
	if apps[0].App != "Goto" || apps[0].AppData != "internal,8000,1" {
		t.Fatalf("compiled %#v", apps)
	}
	err = Validate(route, &References{
		ContextExists: func(string) (bool, error) { return false, nil },
		RouteSteps:    func(string, string) (int, bool, error) { return 0, false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestImportLeavesUnsafeOrGappedRoutesAlone(t *testing.T) {
	_, err := Import([]Application{{Priority: 1, App: "System", AppData: "echo hi"}})
	var imported ImportError
	if !errors.As(err, &imported) || !strings.Contains(imported.Reason, "System") {
		t.Fatalf("unsafe import error=%v", err)
	}
	_, err = Import([]Application{{Priority: 1, App: "Answer"}, {Priority: 3, App: "Hangup"}})
	if !errors.As(err, &imported) || !strings.Contains(err.Error(), "continuous") {
		t.Fatalf("gap import error=%v", err)
	}
}
