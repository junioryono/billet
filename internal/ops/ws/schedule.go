package ws

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// schedule is `billet ws schedule` (#1321): a person's own schedules, each opening a workspace
// of a repository and starting its coding agent on a prompt at each slot of its rule.
func schedule(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet ws schedule ls|show|new|edit|pause|resume|run|rm|runs; " +
			"`billet ws schedule <command> -h` says more")
	}

	switch args[0] {
	case "ls", "list":
		return scheduleList(ctx, env, args[1:])
	case "show":
		return scheduleShow(ctx, env, args[1:])
	case "new", "create":
		return scheduleNew(ctx, env, args[1:])
	case "edit":
		return scheduleEdit(ctx, env, args[1:])
	case "pause":
		return schedulePause(ctx, env, args[1:])
	case "resume":
		return scheduleResume(ctx, env, args[1:])
	case "run":
		return scheduleRun(ctx, env, args[1:])
	case "rm", "remove":
		return scheduleRemove(ctx, env, args[1:])
	case "runs":
		return scheduleRuns(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown ws schedule command %q; try ls, show, new, edit, pause, resume, run, rm or runs",
		args[0])
}

// scheduleFlags are the flags a schedule's rule and its run are given by, on new and edit.
type scheduleFlags struct {
	every                                 *int
	unit, on, onThe, day, at              *string
	prompt, promptFile, ref, golden, mode *string
	timeLimit, after                      *string
}

func addScheduleFlags(fs *flag.FlagSet) scheduleFlags {
	return scheduleFlags{
		every: fs.Int("every", 1, "the rule's interval, 1 to 12"),
		unit:  fs.String("unit", "", "day, week or month"),
		on: fs.String("on", "", "the days of a daily or weekly rule: weekdays, weekends, all, or a list such as "+
			"mon,wed,fri"),
		onThe:  fs.String("on-the", "", "a monthly rule's position: first, second, third, fourth or last"),
		day:    fs.String("day", "", "a monthly rule's day: monday to sunday, day or weekday"),
		at:     fs.String("at", "", "the half hour it runs at in the deployment's timezone: 09:00 or 9:00AM"),
		prompt: fs.String("prompt", "", "what the agent is asked, at most 8 KiB"),
		promptFile: fs.String("prompt-file", "", "a file holding what the agent is asked, `-` for standard "+
			"input"),
		ref:    fs.String("ref", "", "the branch, tag or commit the run's checkout is cloned at; empty, the default"),
		golden: fs.String("golden", "", "the golden its workspace starts from; empty, the repository's newest"),
		mode: fs.String("permission-mode", "", "default, acceptEdits or bypassPermissions; default waits for "+
			"approvals nobody gives an unattended run"),
		timeLimit: fs.String("time-limit", "", "how long a run may run, a Go duration of 5m to 24h; absent, 1h"),
		after: fs.String("after", "", "what becomes of a run's workspace: destroy (guarded), keep, or keep:<N>h "+
			"(then guarded); absent, destroy"),
	}
}

// given says which flags fs was given.
func given(fs *flag.FlagSet) map[string]bool {
	out := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { out[f.Name] = true })

	return out
}

// dayNames are the weekdays as a rule names them, and their short forms.
var dayNames = map[string]string{"mon": "monday", "tue": "tuesday", "wed": "wednesday", "thu": "thursday",
	"fri": "friday", "sat": "saturday", "sun": "sunday"}

// parseDays is --on's days in the wire's words.
func parseDays(on string) []string {
	switch on {
	case "weekdays":
		return []string{"monday", "tuesday", "wednesday", "thursday", "friday"}
	case "weekends":
		return []string{"saturday", "sunday"}
	case "all":
		return []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}
	}

	var out []string

	for _, d := range strings.Split(on, ",") {
		d = strings.ToLower(strings.TrimSpace(d))
		if full, ok := dayNames[d]; ok {
			d = full
		}

		out = append(out, d)
	}

	return out
}

// parseClock is 09:00 or 9:00AM as the wire's HH:MM.
func parseClock(at string) (string, error) {
	s := strings.ToUpper(strings.ReplaceAll(at, " ", ""))
	half := ""

	if strings.HasSuffix(s, "AM") || strings.HasSuffix(s, "PM") {
		s, half = s[:len(s)-2], s[len(s)-2:]
	}

	h, m, ok := strings.Cut(s, ":")
	hour, herr := strconv.Atoi(h)
	minute, merr := strconv.Atoi(m)

	if !ok || herr != nil || merr != nil {
		return "", fmt.Errorf("--at is 09:00 or 9:00AM, not %q", at)
	}

	switch {
	case half != "" && (hour < 1 || hour > 12):
		return "", fmt.Errorf("--at %q: a 12-hour time's hour is 1 to 12", at)
	case half == "AM" && hour == 12:
		hour = 0
	case half == "PM" && hour != 12:
		hour += 12
	}

	return fmt.Sprintf("%02d:%02d", hour, minute), nil
}

// rule is the rule the flags name.
func (f scheduleFlags) rule() (apiwire.ScheduleRule, error) {
	at, err := parseClock(*f.at)
	if err != nil {
		return apiwire.ScheduleRule{}, err
	}

	r := apiwire.ScheduleRule{Interval: *f.every, Unit: *f.unit, Position: *f.onThe, Day: *f.day, At: at}

	if *f.on != "" {
		r.Days = parseDays(*f.on)
	}

	return r, nil
}

// promptText is the prompt --prompt or --prompt-file names, and whether either was given.
func (f scheduleFlags) promptText(stdin io.Reader) (string, bool, error) {
	switch {
	case *f.prompt != "" && *f.promptFile != "":
		return "", false, errors.New("give --prompt or --prompt-file, not both")
	case *f.prompt != "":
		return *f.prompt, true, nil
	case *f.promptFile == "-":
		raw, err := io.ReadAll(io.LimitReader(stdin, 64<<10))

		return string(raw), true, err
	case *f.promptFile != "":
		raw, err := os.ReadFile(*f.promptFile)

		return string(raw), true, err
	}

	return "", false, nil
}

// end is --after as an end policy and its hours.
func (f scheduleFlags) end() (string, int, error) {
	switch after := *f.after; {
	case after == "destroy", after == "keep":
		return after, 0, nil
	case strings.HasPrefix(after, "keep:") && strings.HasSuffix(after, "h"):
		hours, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(after, "keep:"), "h"))
		if err != nil {
			return "", 0, fmt.Errorf("--after keep:<N>h names whole hours, not %q", after)
		}

		return "keep_hours", hours, nil
	}

	return "", 0, fmt.Errorf("--after is destroy, keep or keep:<N>h, not %q", *f.after)
}

// resolveSchedule is the id ref names: an id as it is, or one of the caller's schedules by
// name.
func (c *client) resolveSchedule(ctx context.Context, ref string) (string, error) {
	if workspace.CheckID(ref) == nil {
		return ref, nil
	}

	var list apiwire.ScheduleList
	if err := c.do(ctx, http.MethodGet, "/api/v1/schedules", nil, &list); err != nil {
		return "", err
	}

	for i := range list.Schedules {
		if list.Schedules[i].Name == ref {
			return list.Schedules[i].ID, nil
		}
	}

	return "", fmt.Errorf("you have no schedule named %q", ref)
}

func scheduleList(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule ls", env.Stdout)
	c := addCommon(fs)
	all := fs.Bool("all", false, "include deleted schedules")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var list apiwire.ScheduleList
	if err := cl.do(ctx, http.MethodGet, "/api/v1/schedules?all="+strconv.FormatBool(*all), nil, &list); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, list)
	}

	tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tREPOSITORY\tWHEN\tNEXT RUN")

	for i := range list.Schedules {
		s := &list.Schedules[i]

		next := s.NextRunIn
		switch {
		case s.Deleted:
			next = "deleted"
		case s.Paused:
			next = "paused"
		}

		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, s.Repository, s.Description, next)
	}

	return tw.Flush()
}

func scheduleShow(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule show", env.Stdout)
	c := addCommon(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule show <schedule>")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	id, err := cl.resolveSchedule(ctx, ref)
	if err != nil {
		return err
	}

	var (
		s    apiwire.ScheduleResponse
		runs apiwire.RunList
	)

	if err := cl.do(ctx, http.MethodGet, "/api/v1/schedules/"+url.PathEscape(id), nil, &s); err != nil {
		return err
	}

	if err := cl.do(ctx, http.MethodGet, "/api/v1/schedules/"+url.PathEscape(id)+"/runs", nil, &runs); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, struct {
			Schedule apiwire.ScheduleResponse `json:"schedule"`
			Runs     []apiwire.RunResponse    `json:"runs"`
		}{s, runs.Runs})
	}

	return printSchedule(env.Stdout, &s, runs.Runs)
}

// printSchedule writes s and its runs as the editor reads them.
func printSchedule(w io.Writer, s *apiwire.ScheduleResponse, runs []apiwire.RunResponse) error {
	ref := s.Ref
	if ref == "" {
		ref = "its default branch"
	}

	lines := []string{
		"schedule:    " + s.Name + " (" + s.ID + ")",
		"repository:  " + s.Repository + " at " + ref,
		"when:        " + s.Description,
	}

	switch {
	case s.Deleted:
		lines = append(lines, "next run:    none; the schedule is deleted")
	case s.Paused:
		lines = append(lines, "next run:    none while it is paused")
	case s.NextRunAt != "":
		lines = append(lines, "next run:    Approximately "+s.NextRunIn+" ("+s.NextRunAt+")")
	}

	lines = append(lines, "             Times use the deployment's timezone ("+s.Timezone+"), which its "+
		"operator sets in server.workspaces.schedules.timezone.")

	end := s.End
	if s.End == "keep_hours" {
		end = "keep " + strconv.Itoa(s.KeepHours) + "h, then remove"
	}

	lines = append(lines, "agent:       "+s.Agent+" in "+s.PermissionMode+" mode, for at most "+s.TimeLimit+
		"; then "+end)

	if s.PermissionNote != "" {
		lines = append(lines, "note:        "+s.PermissionNote)
	}

	lines = append(lines, "prompt:      "+strings.ReplaceAll(s.Prompt, "\n", "\n             "))

	// THE WORKSPACES ITS RUNS SUSPENDED, which stay, each counted against the owner's cap,
	// until they resume or remove it.
	if held := suspendedBy(runs); len(held) > 0 {
		lines = append(lines, "stopped:     "+strings.Join(held, ", ")+" (no longer running their runs' agents; "+
			"each still suspended counts against your workspace cap until you resume or remove it)")
	}

	for _, l := range lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}

	return printRuns(w, runs)
}

// restartedWords says how its agent was started again, its guest's word: "" where it was not.
func restartedWords(restarts, ownerStarts int) string {
	var said []string

	switch restarts {
	case 0:
	case 1:
		said = append(said, "its agent restarted once after a crash")
	default:
		said = append(said, fmt.Sprintf("its agent restarted %d times after crashes", restarts))
	}

	switch ownerStarts {
	case 0:
	case 1:
		said = append(said, "started again once by its owner")
	default:
		said = append(said, fmt.Sprintf("started again %d times by its owner", ownerStarts))
	}

	return strings.Join(said, "; ")
}

// printRuns writes a schedule's runs as a table.
func printRuns(w io.Writer, runs []apiwire.RunResponse) error {
	if len(runs) == 0 {
		_, err := fmt.Fprintln(w, "runs:        none yet")

		return err
	}

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SLOT\tSTATE\tOUTCOME\tWORKSPACE\tPULL REQUEST\tSESSION")

	for i := range runs {
		r := &runs[i]

		outcome := r.Outcome
		if r.Reason != "" {
			outcome += " (" + r.Reason + ")"
		}

		// ITS AGENT STARTED AGAIN, AS ITS GUEST SAID (#1464, #1462): a run that finished after a
		// restart reads that way, never as one that ran straight through.
		if again := restartedWords(r.AgentRestarts, r.AgentOwnerStarts); again != "" {
			outcome = strings.TrimSpace(outcome + " [" + again + "]")
		}

		pr := "-"
		switch {
		case r.PRURL != "":
			pr = r.PRURL
		case r.Branch != "":
			pr = "none; branch " + r.Branch + " " + r.BranchPushed
		}

		session := "-"
		if r.SessionTitle != "" {
			session = strconv.Quote(r.SessionTitle) + " at " + r.SessionURL
		}

		name := orDash(r.WorkspaceName)

		switch r.Suspension {
		case "requested":
			name += " (suspend asked)"
		case "done":
			name += " (no longer running the run's agent; if suspended, counts against your cap)"
		case "refused":
			name += " (not suspended yet: it cannot be suspended now)"
		}

		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Slot, r.State, outcome, name, pr, session)
	}

	return tw.Flush()
}

// suspendedBy is the workspaces runs suspended to stop their agents, as each run recorded it.
func suspendedBy(runs []apiwire.RunResponse) []string {
	var held []string

	for i := range runs {
		if runs[i].Suspension == "done" && runs[i].WorkspaceName != "" {
			held = append(held, runs[i].WorkspaceName)
		}
	}

	return held
}

// oneSchedule is the one schedule args name, by its id or its name, after its flags.
func oneSchedule(fs *flag.FlagSet, args []string, usage string) (string, error) {
	ref, err := cli.ParseWithName(fs, args)
	if err != nil {
		return "", err
	}

	if ref == "" {
		return "", fmt.Errorf("usage: %s: a schedule is named by its id or its name (`billet ws schedule ls` "+
			"lists them)", usage)
	}

	return ref, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

func scheduleNew(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule new", env.Stdout)
	c := addCommon(fs)
	name := fs.String("name", "", "the schedule's name, a lowercase DNS label of at most 40 (required)")
	repository := fs.String("repository", "", "the repository, owner/name (required)")
	f := addScheduleFlags(fs)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	rule, err := f.rule()
	if err != nil {
		return err
	}

	prompt, _, err := f.promptText(env.Stdin)
	if err != nil {
		return err
	}

	req := apiwire.ScheduleRequest{Name: *name, Repository: *repository, Ref: *f.ref, Golden: *f.golden,
		Prompt: prompt, PermissionMode: *f.mode, TimeLimit: *f.timeLimit, Rule: rule}

	if *f.after != "" {
		if req.End, req.KeepHours, err = f.end(); err != nil {
			return err
		}
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var s apiwire.ScheduleResponse
	if err := cl.do(ctx, http.MethodPost, "/api/v1/schedules", req, &s); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, s)
	}

	return printSchedule(env.Stdout, &s, nil)
}

func scheduleEdit(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule edit", env.Stdout)
	c := addCommon(fs)
	f := addScheduleFlags(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule edit <schedule> [flags]")
	if err != nil {
		return err
	}

	set := given(fs)

	var edit apiwire.ScheduleEdit

	if set["every"] || set["unit"] || set["on"] || set["on-the"] || set["day"] || set["at"] {
		if !set["unit"] || !set["at"] {
			return errors.New("a changed rule names --unit and --at, and the rest it needs, whole")
		}

		rule, err := f.rule()
		if err != nil {
			return err
		}

		edit.Rule = &rule
	}

	prompt, ok, err := f.promptText(env.Stdin)
	if err != nil {
		return err
	}

	if ok {
		edit.Prompt = &prompt
	}

	for flagName, into := range map[string]**string{"ref": &edit.Ref, "golden": &edit.Golden,
		"permission-mode": &edit.PermissionMode, "time-limit": &edit.TimeLimit} {
		if set[flagName] {
			v := fs.Lookup(flagName).Value.String()
			*into = &v
		}
	}

	if set["after"] {
		end, hours, err := f.end()
		if err != nil {
			return err
		}

		edit.End, edit.KeepHours = &end, &hours
	}

	return scheduleChange(ctx, env, c, ref, edit)
}

func schedulePause(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule pause", env.Stdout)
	c := addCommon(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule pause <schedule>")
	if err != nil {
		return err
	}

	paused := true

	return scheduleChange(ctx, env, c, ref, apiwire.ScheduleEdit{Paused: &paused})
}

func scheduleResume(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule resume", env.Stdout)
	c := addCommon(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule resume <schedule>")
	if err != nil {
		return err
	}

	paused := false

	return scheduleChange(ctx, env, c, ref, apiwire.ScheduleEdit{Paused: &paused})
}

// scheduleChange sends edit to the schedule ref names, and prints what it became.
func scheduleChange(ctx context.Context, env cli.Env, c common, ref string, edit apiwire.ScheduleEdit) error {
	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	id, err := cl.resolveSchedule(ctx, ref)
	if err != nil {
		return err
	}

	var s apiwire.ScheduleResponse
	if err := cl.do(ctx, http.MethodPatch, "/api/v1/schedules/"+url.PathEscape(id), edit, &s); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, s)
	}

	return printSchedule(env.Stdout, &s, nil)
}

func scheduleRun(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule run", env.Stdout)
	c := addCommon(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule run <schedule>")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	id, err := cl.resolveSchedule(ctx, ref)
	if err != nil {
		return err
	}

	var run apiwire.RunResponse
	if err := cl.do(ctx, http.MethodPost, "/api/v1/schedules/"+url.PathEscape(id)+"/run", nil, &run); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, run)
	}

	return printRuns(env.Stdout, []apiwire.RunResponse{run})
}

func scheduleRemove(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule rm", env.Stdout)
	c := addCommon(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule rm <schedule>")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	id, err := cl.resolveSchedule(ctx, ref)
	if err != nil {
		return err
	}

	var s apiwire.ScheduleResponse
	if err := cl.do(ctx, http.MethodDelete, "/api/v1/schedules/"+url.PathEscape(id), nil, &s); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, s)
	}

	_, err = fmt.Fprintf(env.Stdout, "deleted schedule %s; its runs' history is kept\n", s.Name)

	return err
}

func scheduleRuns(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws schedule runs", env.Stdout)
	c := addCommon(fs)

	ref, err := oneSchedule(fs, args, "billet ws schedule runs <schedule>")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	id, err := cl.resolveSchedule(ctx, ref)
	if err != nil {
		return err
	}

	var runs apiwire.RunList
	if err := cl.do(ctx, http.MethodGet, "/api/v1/schedules/"+url.PathEscape(id)+"/runs", nil, &runs); err != nil {
		return err
	}

	if *c.asJSON {
		return printJSON(env.Stdout, runs)
	}

	return printRuns(env.Stdout, runs.Runs)
}
