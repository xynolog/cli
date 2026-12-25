package launcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xynolog/sdk/go/api"
)

// runtimeDriver: a container runtime the launcher drives, and how: the
// command whose success says it answers, and what is said when it refuses.
type runtimeDriver struct {
	name string
	// check: the arguments, after the runtime's name, of the command that
	// ends with success when the runtime answers.
	check []string
	// refuses: what is said when the check fails: which check, and how to
	// start the runtime.
	refuses string
}

// runtimeDrivers: the runtimes, in the order the launcher prefers them when
// nothing chooses one. Runtime.json lists them in this order
// (TestControlRuntimesAreTheLaunchers).
var runtimeDrivers = []runtimeDriver{
	{name: "container", check: []string{"system", "status"},
		refuses: "`container system status` failed: Apple container's API server is not running. Start it: container system start"},
	{name: "podman", check: []string{"info"},
		refuses: "`podman info` failed: the Podman machine is not running. Start it: podman machine start"},
	{name: "docker", check: []string{"info"},
		refuses: "`docker info` failed: the Docker daemon is not running. Start Docker Desktop, or dockerd."},
}

// runtimeOrder: the runtimes' names, in runtimeDrivers' order. They are the
// argv variants of one mechanism, running a container, and the only values
// here: `codespace` is a PLATFORM, parsed off the same flag but onto the
// other axis, and it dispatches before selection ever runs.
var runtimeOrder = func() []string {
	names := make([]string, len(runtimeDrivers))
	for i, d := range runtimeDrivers {
		names[i] = d.name
	}
	return names
}()

func driverOf(rt string) runtimeDriver {
	for _, d := range runtimeDrivers {
		if d.name == rt {
			return d
		}
	}
	panic("no runtime " + rt)
}

// runtimeAnswerBound: how long the launcher waits for a runtime's check to
// end (runtimes.status's 10 seconds).
const runtimeAnswerBound = 10 * time.Second

// runtimeStartBound: how long runtime.start waits for the runtime it starts
// to answer (its 120 seconds).
const runtimeStartBound = 120 * time.Second

// runtimeAsked: how often runtime.start asks a runtime it started whether it
// answers yet.
const runtimeAsked = 2 * time.Second

// askRuntime: whether rt answers its check within runtimeAnswerBound, and
// before ctx ends: answers when the check ends with success, refuses when it
// ends otherwise, no-verdict when it does not end in time, is ended by a
// signal, or cannot be run, as for a runtime not on PATH.
func askRuntime(ctx context.Context, rt string) api.RuntimeVerdict {
	if !onPath(rt) {
		return api.RuntimeVerdictNoVerdict
	}
	ctx, cancel := context.WithTimeout(ctx, runtimeAnswerBound)
	defer cancel()
	// Its output goes to the null device, through no pipe, so a check killed
	// at the bound is waited for no longer, whatever it left running.
	err := exec.CommandContext(ctx, rt, driverOf(rt).check...).Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return api.RuntimeVerdictAnswers
	case ctx.Err() != nil:
		return api.RuntimeVerdictNoVerdict
	case errors.As(err, &exit) && exit.Exited():
		return api.RuntimeVerdictRefuses
	default:
		return api.RuntimeVerdictNoVerdict
	}
}

// askRuntimes: each runtime, in runtimeOrder, with whether this machine has
// it and whether it answers, every one asked at once.
func askRuntimes() []api.RuntimeState {
	states := make([]api.RuntimeState, len(runtimeOrder))
	var wg sync.WaitGroup
	for i, rt := range runtimeOrder {
		states[i] = api.RuntimeState{Name: api.Runtime(rt), Found: onPath(rt)}
		wg.Go(func() { states[i].Verdict = askRuntime(context.Background(), rt) })
	}
	wg.Wait()
	return states
}

// refuseUnanswered: the refusal of a request under rt, which gave verdict,
// not answers: its check failed, and the fix; or it did not answer in time.
func refuseUnanswered(u *UI, rt string, verdict api.RuntimeVerdict) {
	code := api.ControlErrorCodeRuntimeNotAnswering
	if verdict == api.RuntimeVerdictRefuses {
		code = api.ControlErrorCodeRuntimeNotRunning
	}
	u.Refuse(code, "%s", unanswered(rt, verdict))
}

// unanswered: what rt's verdict, refuses or no-verdict, says of it.
func unanswered(rt string, verdict api.RuntimeVerdict) string {
	if verdict == api.RuntimeVerdictRefuses {
		return driverOf(rt).refuses
	}
	return fmt.Sprintf("%s did not answer within %s when asked whether it runs (%s).",
		rt, took(runtimeAnswerBound), strings.Join(append([]string{rt}, driverOf(rt).check...), " "))
}

// preflightRuntime: whether a request may go on under rt: it answers. Every
// start asks before it reads a secret, so a start under a runtime that is not
// running asks the person for nothing.
func preflightRuntime(u *UI, rt string) bool {
	verdict := askRuntime(context.Background(), rt)
	if verdict != api.RuntimeVerdictAnswers {
		refuseUnanswered(u, rt, verdict)
		return false
	}
	return true
}

// machineRuntime: the runtime a start uses when no stack's record names one:
// the machine's choice (xynolog settings runtime) when this machine has it,
// else the first of runtimeOrder it has; "" when it has none. saved: whether
// it is the machine's choice.
func machineRuntime() (rt string, saved bool) {
	if choice := loadRoots().Runtime; choice != "" && onPath(choice) {
		return choice, true
	}
	if found := installedRuntimes(); len(found) > 0 {
		return found[0], false
	}
	return "", false
}

// recordedRuntime: the runtime the record of the local stack keyed key names,
// when this machine has it; "" otherwise. A record whose runtime is not here
// is stale, and binds nothing.
func recordedRuntime(ss *StackSet, key string) string {
	if st := localStack(ss, key); st != nil && st.Runtime != "" && onPath(st.Runtime) {
		return st.Runtime
	}
	return ""
}

// startRuntime: the runtime a start of the knowledge base keyed key that
// names none uses: the one its stack's record names, else machineRuntime's.
func startRuntime(ss *StackSet, key string) string {
	if rt := recordedRuntime(ss, key); rt != "" {
		return rt
	}
	rt, _ := machineRuntime()
	return rt
}

// runtimeStarter: the command that starts rt, or, for a runtime the launcher
// cannot start, nil and how to start it. Apple container's start is told not
// to install a kernel, as no terminal is there to ask; Docker is started as
// Docker Desktop's app, only when the docker on PATH is that app's.
func runtimeStarter(rt string) (argv []string, how string) {
	switch rt {
	case "container":
		return []string{"container", "system", "start", "--disable-kernel-install"}, ""
	case "podman":
		return []string{"podman", "machine", "start"}, ""
	}
	path, _ := exec.LookPath("docker")
	if real, err := filepath.EvalSymlinks(path); err == nil {
		if app, _, ok := strings.Cut(filepath.ToSlash(real), "/Docker.app/"); ok {
			return []string{"open", app + "/Docker.app"}, ""
		}
	}
	return nil, fmt.Sprintf("The docker on PATH (%s) is not Docker Desktop's, so xynolog cannot start it. Start its daemon as its vendor says: on Linux, the system's service manager runs dockerd.", path)
}

// startContainerRuntime starts rt, unless it answers already, and waits for
// it to answer, all within runtimeStartBound: runtime.start, and xynolog
// runtime start. ok=false: refused or failed, and said through u.
func startContainerRuntime(u *UI, rt string) bool {
	if !onPath(rt) {
		u.Refuse(api.ControlErrorCodeRuntimeUnavailable, "%s is not on PATH.", rt)
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), runtimeStartBound)
	defer cancel()
	if askRuntime(ctx, rt) == api.RuntimeVerdictAnswers {
		u.Ok("%s is running.", rt)
		return true
	}
	argv, how := runtimeStarter(rt)
	if argv == nil {
		u.Refuse(api.ControlErrorCodeRuntimeNotStartable, "%s", how)
		return false
	}
	u.Log("Starting %s %s", rt, u.Dim("("+strings.Join(argv, " ")+")"))
	// The starter's output goes to a file, not a pipe: a daemon it leaves
	// running may hold that open, and the start does not wait for it.
	said, err := os.CreateTemp("", "xynolog-runtime-start.*")
	if err != nil {
		u.Fail("%v", err)
		return false
	}
	defer os.Remove(said.Name())
	defer said.Close()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = said, said
	if err := cmd.Run(); err != nil {
		if text, _ := os.ReadFile(said.Name()); len(bytes.TrimSpace(text)) > 0 {
			err = fmt.Errorf("%v: %s", err, bytes.TrimSpace(text))
		}
		u.Fail("%s failed: %v", strings.Join(argv, " "), err)
		return false
	}
	for {
		if askRuntime(ctx, rt) == api.RuntimeVerdictAnswers {
			u.Ok("%s is running.", rt)
			return true
		}
		select {
		case <-ctx.Done():
			u.Refuse(api.ControlErrorCodeRuntimeNotAnswering, "%s did not answer within %s of runtime start.", rt, took(runtimeStartBound))
			return false
		case <-time.After(runtimeAsked):
		}
	}
}

// imageHereArgs: the arguments, after rt's name, of the command that ends
// with success when img is on this machine.
func imageHereArgs(rt, img string) []string {
	if rt == "podman" {
		return []string{"image", "exists", img}
	}
	return []string{"image", "inspect", img}
}

// builtHere: those of images that are built on this machine (locallyBuilt),
// each once, in order.
func builtHere(images []string) []string {
	var out []string
	for _, img := range images {
		if locallyBuilt(img) && !slices.Contains(out, img) {
			out = append(out, img)
		}
	}
	return out
}

// preflightImages: whether each image built on this machine (locallyBuilt)
// among images is here under rt. Such an image is never pulled, so without
// it a start would ask for every secret and then fail on the registry's 404;
// every start asks before it reads a secret. ok=false: refused, and said.
func preflightImages(u *UI, rt string, images []string) bool {
	var missing, targets []string
	for _, img := range builtHere(images) {
		if runSilent(rt, imageHereArgs(rt, img)...) != nil {
			missing = append(missing, img)
			targets = append(targets, "make "+strings.TrimSuffix(strings.TrimPrefix(img, imageRegistry+"/xynolog-"), ":local"))
		}
	}
	if len(missing) == 0 {
		return true
	}
	u.Refuse(api.ControlErrorCodeImageMissing, "Not on this machine under %s, which builds them and pulls none: %s. Build them in a checkout of xynolog/images: make build builds every image, or %s.",
		rt, strings.Join(missing, ", "), strings.Join(targets, ", "))
	return false
}

// preflight: the dry run's account of preflightRuntime and preflightImages.
func (x *planExec) preflight(images []string) {
	x.c("preflight, before any secret is read: refused unless %s answers within %s, and each image built on this machine is here", x.rt, took(runtimeAnswerBound))
	x.p(driverOf(x.rt).check...)
	for _, img := range builtHere(images) {
		x.p(imageHereArgs(x.rt, img)...)
	}
}

// startImages: the images of Xynolog's own a start runs: each of the stack's
// services it starts, the workers' when one runs, and the Browser's.
func startImages(plan *launchPlan, browser browserDocument, opts startOptions) []string {
	var images []string
	if plan != nil {
		for _, svc := range stackServices {
			if plan.runs(svc) && opts.includes(svc) {
				images = append(images, plan.Images[svc])
			}
		}
		if len(plan.Workers.runs) > 0 && opts.includes("worker") {
			images = append(images, plan.Images["worker"])
		}
	}
	if opts.includes("browser") {
		images = append(images, string(browser.spec.Image))
	}
	return images
}

// runtimeUsage: xynolog runtime's help.
func runtimeUsage() string {
	return fmt.Sprintf(`Usage: xynolog runtime start <runtime>

Start a container runtime this machine has (%s), and wait until it
answers, up to %s. One that answers already is left as it is. Apple
container starts without installing a kernel. Docker starts as Docker
Desktop's app, and only when the docker on PATH is that app's.

  --help   Show this help
`, strings.Join(runtimeOrder, ", "), took(runtimeStartBound))
}

// Runtime: xynolog runtime start <runtime>, as runtime.start does it.
func Runtime(args []string) int {
	u := NewUI(false)
	var words []string
	for _, a := range args {
		switch {
		case a == "--help" || a == "-h":
			fmt.Print(runtimeUsage())
			return 0
		case a != "" && a[0] == '-':
			u.Fail("Unknown argument: %s", a)
			return 1
		default:
			words = append(words, a)
		}
	}
	if len(words) != 2 || words[0] != "start" {
		u.Fail("Name the runtime to start: xynolog runtime start <runtime>")
		fmt.Fprint(os.Stderr, runtimeUsage())
		return 1
	}
	if !slices.Contains(runtimeOrder, words[1]) {
		u.Fail("Unknown runtime '%s' (expected one of: %s)", words[1], strings.Join(runtimeOrder, ", "))
		return 1
	}
	if !startContainerRuntime(u, words[1]) {
		return 1
	}
	return 0
}

// runtimeAnswers: one report's ask of each runtime on PATH, made once before
// anything is inspected, and the runtimes that left a row of it unknown. nil
// for a caller that asked none, whose runtime answered its own preflight:
// every runtime is then inspected under.
type runtimeAnswers struct {
	unanswered  map[string]api.RuntimeVerdict // each runtime on PATH that did not answer, and its verdict
	leftUnknown map[string]bool               // each of them some row would have been inspected under
}

// askRuntimesOnce: runtimeAnswers, every runtime on PATH asked at once.
func askRuntimesOnce() *runtimeAnswers {
	a := &runtimeAnswers{unanswered: map[string]api.RuntimeVerdict{}, leftUnknown: map[string]bool{}}
	for _, s := range askRuntimes() {
		if s.Found && s.Verdict != api.RuntimeVerdictAnswers {
			a.unanswered[string(s.Name)] = s.Verdict
		}
	}
	return a
}

// inspect: the state of the container name under the first of runtimes that
// answered and holds it, asking none that did not. unknown: none that answered
// holds it, and runsUnder, the runtime that would run it, did not answer, so
// nothing says whether it holds it; rt is then runsUnder. A runtime that did
// not answer and would not run it is passed over.
func (a *runtimeAnswers) inspect(runtimes []string, name, runsUnder string) (state, rt string, unknown bool) {
	if a == nil {
		state, rt = containerState(runtimes, name)
		return state, rt, false
	}
	asked := slices.DeleteFunc(slices.Clone(runtimes), func(r string) bool {
		_, unanswering := a.unanswered[r]
		return unanswering
	})
	if state, rt = containerState(asked, name); state != "" {
		return state, rt, false
	}
	if _, unanswering := a.unanswered[runsUnder]; !unanswering {
		return "", "", false
	}
	a.leftUnknown[runsUnder] = true
	return "", runsUnder, true
}

// warnUnknown warns of each runtime that left a row of the report unknown,
// saying why.
func (a *runtimeAnswers) warnUnknown(u *UI) {
	for _, rt := range runtimeOrder {
		if a.leftUnknown[rt] {
			u.Warn("%s Nothing under it was inspected: its services read unknown.", unanswered(rt, a.unanswered[rt]))
		}
	}
}
