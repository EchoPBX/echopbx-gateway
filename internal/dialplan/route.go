// Package dialplan is the EchoPBX call-routing model. A route is one extension
// inside one context. Asterisk priorities are compiled from its steps.
package dialplan

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxSteps        = 40
	defaultDialSecs = 30
	maxNameRunes    = 80
	maxNoOpRunes    = 80
)

type Step struct {
	Kind       string `json:"kind"`
	EndpointID string `json:"endpointId,omitempty"`
	Timeout    int    `json:"timeout,omitempty"`
	Media      string `json:"media,omitempty"`
	Seconds    int    `json:"seconds,omitempty"`
	Cause      int    `json:"cause,omitempty"`
	Context    string `json:"context,omitempty"`
	Extension  string `json:"extension,omitempty"`
	Priority   string `json:"priority,omitempty"`
	TargetStep int    `json:"targetStep,omitempty"`
	Text       string `json:"text,omitempty"`
	App        string `json:"app,omitempty"`
	AppData    string `json:"appData,omitempty"`
}

type Route struct {
	ID        string `json:"id,omitempty"`
	Context   string `json:"context"`
	Extension string `json:"extension"`
	Name      string `json:"name"`
	Managed   bool   `json:"managed"`
	ReadOnly  bool   `json:"readOnly"`
	Reason    string `json:"readOnlyReason,omitempty"`
	Steps     []Step `json:"steps"`
}

type Application struct {
	Priority int
	App      string
	AppData  string
}

// References resolves dial targets and goto destinations. Nil skips those checks.
type References struct {
	EndpointExists func(endpointID string) (bool, error)
	ContextExists  func(contextName string) (bool, error)
	RouteSteps     func(contextName, extension string) (int, bool, error)
	// GotoAllowed limits which contexts a goto may name. Nil allows any.
	GotoAllowed func(contextName string) (bool, error)
}

type ImportError struct{ Reason string }

func (e ImportError) Error() string { return e.Reason }

var ErrInvalid = errors.New("invalid dialplan")

var (
	contextPattern  = regexp.MustCompile(`^echopbx-[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	literalPattern  = regexp.MustCompile(`^[0-9]{1,16}$`)
	asteriskPattern = regexp.MustCompile(`^_[0-9XZN.*#]{1,16}$`)
	endpointPattern = regexp.MustCompile(`^echopbx_(?:t[0-9]{3}_)?[0-9]{2,12}$`)
	mediaPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,63}$`)
)

func ValidContext(name string) bool { return contextPattern.MatchString(name) }

func ValidExtension(extension string) bool {
	return literalPattern.MatchString(extension) || asteriskPattern.MatchString(extension)
}

// gotoFields reads the three Goto parameters. They are free text: only the
// context is checked, and only when References.GotoAllowed is set. The characters are limited to what
// Asterisk can store in one application argument.
func gotoFields(step Step) (string, string, string, bool) {
	contextName := strings.TrimSpace(step.Context)
	extension := strings.TrimSpace(step.Extension)
	priority := strings.TrimSpace(step.Priority)
	if priority == "" && step.TargetStep > 0 {
		priority = strconv.Itoa(step.TargetStep)
	}
	if !validGotoField(contextName) || !validGotoField(extension) || !validGotoField(priority) {
		return "", "", "", false
	}
	return contextName, extension, priority, true
}

func validGotoField(value string) bool {
	if value == "" || len(value) > 40 {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case strings.ContainsRune("_./@'+*#- ", r):
		default:
			return false
		}
	}
	return true
}

func Validate(route Route, refs *References) error {
	route.Name = strings.TrimSpace(route.Name)
	if !ValidContext(route.Context) {
		return invalid("context must start with echopbx- and use lowercase letters, digits, and hyphens")
	}
	if !ValidExtension(route.Extension) {
		return invalid("extension must be a number or a pattern such as _9X.")
	}
	if utf8.RuneCountInString(route.Name) > maxNameRunes {
		return invalid("route name must be 80 characters or fewer")
	}
	if len(route.Steps) == 0 || len(route.Steps) > maxSteps {
		return invalid("a route needs between 1 and 40 steps")
	}
	for i, step := range route.Steps {
		if err := validateStep(route, i, step); err != nil {
			return err
		}
		if refs == nil {
			continue
		}
		if err := validateStepReference(route, i, step, refs); err != nil {
			return err
		}
	}
	return nil
}

func Compile(route Route) ([]Application, error) {
	if err := Validate(route, nil); err != nil {
		return nil, err
	}
	apps := make([]Application, 0, len(route.Steps))
	for _, step := range route.Steps {
		app, data, err := application(step)
		if err != nil {
			return nil, err
		}
		apps = append(apps, Application{Priority: len(apps) + 1, App: app, AppData: data})
	}
	return apps, nil
}

func Import(priorities []Application) ([]Step, error) {
	if len(priorities) == 0 || len(priorities) > maxSteps {
		return nil, ImportError{Reason: "the Asterisk route does not have a usable list of steps"}
	}
	steps := make([]Step, 0, len(priorities))
	for i, priority := range priorities {
		if priority.Priority != i+1 {
			return nil, ImportError{Reason: "Asterisk priorities are not a continuous list starting at 1"}
		}
		step, err := importStep(priority)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func validateStep(route Route, index int, step Step) error {
	where := fmt.Sprintf("step %d", index+1)
	switch step.Kind {
	case "answer":
		return nil
	case "dial":
		if !endpointPattern.MatchString(step.EndpointID) {
			return invalid(where + " must ring an EchoPBX extension")
		}
		if step.Timeout != 0 && (step.Timeout < 5 || step.Timeout > 120) {
			return invalid(where + " ring time must be between 5 and 120 seconds")
		}
	case "playback":
		if !mediaPattern.MatchString(step.Media) || strings.Contains(step.Media, "..") {
			return invalid(where + " needs a prompt name without spaces")
		}
	case "wait":
		if step.Seconds < 1 || step.Seconds > 30 {
			return invalid(where + " wait must be between 1 and 30 seconds")
		}
	case "hangup":
		if step.Cause != 0 && (step.Cause < 1 || step.Cause > 127) {
			return invalid(where + " hangup cause must be between 1 and 127")
		}
	case "goto":
		contextName, extension, priority, ok := gotoFields(step)
		if !ok {
			return invalid(where + " needs a context, an extension, and a priority")
		}
		if contextName == route.Context && extension == route.Extension && priority == strconv.Itoa(index+1) {
			return invalid(where + " cannot jump to itself")
		}
	case "noop":
		text := strings.TrimSpace(step.Text)
		if strings.ContainsAny(text, ",;\"\r\n") || utf8.RuneCountInString(text) > maxNoOpRunes {
			return invalid(where + " note must be 80 characters or fewer and cannot contain commas")
		}
	default:
		return invalid(where + " uses an unsupported action")
	}
	return nil
}

func validateStepReference(route Route, index int, step Step, refs *References) error {
	where := fmt.Sprintf("step %d", index+1)
	switch step.Kind {
	case "dial":
		if refs.EndpointExists == nil {
			return nil
		}
		ok, err := refs.EndpointExists(step.EndpointID)
		if err != nil {
			return err
		}
		if !ok {
			return invalid(where + " rings an extension EchoPBX does not have")
		}
	case "goto":
		if refs.GotoAllowed == nil {
			return nil
		}
		ok, err := refs.GotoAllowed(strings.TrimSpace(step.Context))
		if err != nil {
			return err
		}
		if !ok {
			return invalid(where + " jumps to a context this tenant does not have")
		}
	}
	return nil
}

func application(step Step) (string, string, error) {
	switch step.Kind {
	case "answer":
		return "Answer", "", nil
	case "dial":
		timeout := step.Timeout
		if timeout == 0 {
			timeout = defaultDialSecs
		}
		if timeout == defaultDialSecs {
			return "Dial", "PJSIP/" + step.EndpointID, nil
		}
		return "Dial", fmt.Sprintf("PJSIP/%s,%d", step.EndpointID, timeout), nil
	case "playback":
		return "Playback", step.Media, nil
	case "wait":
		return "Wait", strconv.Itoa(step.Seconds), nil
	case "hangup":
		if step.Cause == 0 {
			return "Hangup", "", nil
		}
		return "Hangup", strconv.Itoa(step.Cause), nil
	case "goto":
		contextName, extension, priority, ok := gotoFields(step)
		if !ok {
			return "", "", invalid("goto needs a context, an extension, and a priority")
		}
		return "Goto", fmt.Sprintf("%s,%s,%s", contextName, extension, priority), nil
	case "noop":
		return "NoOp", strings.TrimSpace(step.Text), nil
	default:
		return "", "", invalid("unsupported action")
	}
}

func importStep(priority Application) (Step, error) {
	data := strings.TrimSpace(priority.AppData)
	switch priority.App {
	case "Answer":
		if data != "" {
			return Step{}, ImportError{Reason: "Answer has arguments this editor does not keep"}
		}
		return Step{Kind: "answer"}, nil
	case "Dial":
		endpoint, timeout, ok := parseDial(data)
		if !ok {
			return Step{}, ImportError{Reason: "Dial uses a target this editor does not keep"}
		}
		return Step{Kind: "dial", EndpointID: endpoint, Timeout: timeout}, nil
	case "Playback":
		if !mediaPattern.MatchString(data) || strings.Contains(data, "..") {
			return Step{}, ImportError{Reason: "Playback uses a prompt this editor does not keep"}
		}
		return Step{Kind: "playback", Media: data}, nil
	case "Wait":
		seconds, err := strconv.Atoi(data)
		if err != nil || seconds < 1 || seconds > 30 {
			return Step{}, ImportError{Reason: "Wait uses a duration this editor does not keep"}
		}
		return Step{Kind: "wait", Seconds: seconds}, nil
	case "Hangup":
		if data == "" {
			return Step{Kind: "hangup"}, nil
		}
		cause, err := strconv.Atoi(data)
		if err != nil || cause < 1 || cause > 127 {
			return Step{}, ImportError{Reason: "Hangup uses a cause this editor does not keep"}
		}
		return Step{Kind: "hangup", Cause: cause}, nil
	case "Goto":
		parts := strings.Split(data, ",")
		if len(parts) != 3 {
			return Step{}, ImportError{Reason: "Goto uses a destination this editor does not keep"}
		}
		contextName, extension, priority := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
		if !validGotoField(contextName) || !validGotoField(extension) || !validGotoField(priority) {
			return Step{}, ImportError{Reason: "Goto uses a destination this editor does not keep"}
		}
		step := Step{Kind: "goto", Context: contextName, Extension: extension, Priority: priority}
		if target, err := strconv.Atoi(priority); err == nil {
			step.TargetStep = target
		}
		return step, nil
	case "NoOp":
		if rest, ok := strings.CutPrefix(data, noDevice); ok {
			id, timeout, hasTimeout := strings.Cut(rest, ",")
			target := "PJSIP/" + id
			if hasTimeout {
				target += "," + timeout
			}
			if endpoint, seconds, ok := parseDial(target); ok && endpoint == id {
				return Step{Kind: "dial", EndpointID: endpoint, Timeout: seconds}, nil
			}
		}
		if strings.ContainsAny(data, ",;\"\r\n") || utf8.RuneCountInString(data) > maxNoOpRunes {
			return Step{}, ImportError{Reason: "NoOp uses text this editor does not keep"}
		}
		return Step{Kind: "noop", Text: data}, nil
	default:
		return Step{}, ImportError{Reason: "uses the Asterisk application " + priority.App + ", which this editor does not change"}
	}
}

func parseDial(data string) (string, int, bool) {
	parts := strings.Split(data, ",")
	if len(parts) > 2 {
		return "", 0, false
	}
	endpoint, ok := dialedEndpoint(parts[0])
	if !ok {
		return "", 0, false
	}
	if len(parts) == 1 {
		return endpoint, defaultDialSecs, true
	}
	timeout, err := strconv.Atoi(parts[1])
	if err != nil || timeout < 5 || timeout > 120 {
		return "", 0, false
	}
	return endpoint, timeout, true
}

func invalid(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, message)
}
