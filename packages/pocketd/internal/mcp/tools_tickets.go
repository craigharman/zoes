package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"pocketd/internal/board"
	"pocketd/internal/orch"
	"pocketd/internal/proto"
	"pocketd/internal/registry"
	"pocketd/internal/terminal"
	"pocketd/internal/worktree"
)

// ticketsListed bounds what one zoes_ticket_list answers.
const ticketsListed = 200

const ticketKeywords = "ticket board"

func ticketTools() []Tool {
	return []Tool{
		{Name: "zoes_ticket_list", Group: "tickets", Keywords: ticketKeywords,
			Description: "List the tickets of this session's project on the user's Board. The Board holds every project's: name another with project, or set allProjects when the user asks for all of them. Filter by column or text. Closed and merged ones are left out unless closed is true or column asks for them. Also lists the Board's labels.",
			Schema:      `{"type":"object","properties":{"project":{"type":"string","description":"A project's name or path; omitted is this session's."},"allProjects":{"type":"boolean"},"column":{"type":"string","enum":["todo","queued","working","needsYou","done","inReview","merged","closed"]},"query":{"type":"string","description":"Text in the title or prompt."},"closed":{"type":"boolean"}}}`,
			Run:         ticketList},
		{Name: "zoes_ticket_read", Group: "tickets", Keywords: ticketKeywords,
			Description: "Read a ticket on the Board by its number: its whole prompt, comments and activity.",
			Schema:      `{"type":"object","required":["number"],"properties":{"number":{"type":"integer"}}}`,
			Run:         ticketRead},
		{Name: "zoes_ticket_save", Group: "tickets", Keywords: ticketKeywords,
			Description: "Add a ticket to the Board, or edit the one number names, changing only the fields given. A new one needs a prompt: everything an agent needs to do the work. It waits in To do. Set start only when the user asks for the work to start: it runs an agent in a worktree of its own. A ticket that has started takes only a new priority and labels.",
			Schema: `{"type":"object","properties":{"number":{"type":"integer","description":"The ticket to edit; omitted adds one."},"title":{"type":"string","description":"At most 200 characters; omitted takes the prompt's first line."},"prompt":{"type":"string"},` +
				`"project":{"type":"string","description":"A project's name or path. Leave it out unless the user names another project: the ticket then goes in this session's own, so don't ask which."},"agent":{"type":"string","description":"The agent that does it; omitted is this session's."},"base":{"type":"string","description":"The branch its worktree starts from; empty is the project's default."},` +
				`"priority":{"type":"integer","minimum":0,"maximum":4,"description":"1 is urgent, 4 low, 0 none."},"labels":{"type":"array","items":{"type":"string"},"description":"Replaces its labels. Reuse those zoes_ticket_list gives; a new one is made."},"start":{"type":"boolean"}}}`,
			Run: ticketSave},
		{Name: "zoes_ticket_set", Group: "tickets", Keywords: ticketKeywords,
			Description: "Change where tickets on the Board stand, one or many at once. done completes them: use it when the user says to complete or finish tickets. todo puts them back in To do. close takes them off the Board and reopen brings them back; their worktree and session stay. start runs an agent on each, so only when the user asks. Each ticket gets its own result; tell the user which were skipped.",
			Schema: `{"type":"object","required":["numbers","action"],"properties":{"numbers":{"type":"array","minItems":1,"items":{"type":"integer"}},"action":{"type":"string","enum":["start","todo","done","close","reopen"]},` +
				`"includeActive":{"type":"boolean","description":"Also change tickets whose agent is starting, working or waiting on the user, which are skipped otherwise. The agent isn't stopped. Only when the user says so."}}}`,
			Run: ticketSet},
		{Name: "zoes_ticket_comment", Group: "tickets", Keywords: ticketKeywords,
			Description: "Add a comment to a ticket on the Board.",
			Schema:      `{"type":"object","required":["number","text"],"properties":{"number":{"type":"integer"},"text":{"type":"string"}}}`,
			Run:         ticketComment},
	}
}

func tickets(c *Call) (Board, error) {
	b := c.Host.Board()
	if b == nil {
		return nil, fail(orch.CodeUnavailable, "The Board is off")
	}
	return b, nil
}

// ticketFailure is err as the tools answer it.
func ticketFailure(err error) error {
	switch {
	case errors.Is(err, board.ErrInvalid):
		return fail(orch.CodeInvalid, err.Error())
	case errors.Is(err, board.ErrUnknown):
		return fail(orch.CodeNotFound, err.Error())
	case errors.Is(err, board.ErrBusy), errors.Is(err, board.ErrStarted):
		return fail(orch.CodeConflict, err.Error())
	case errors.Is(err, registry.ErrUnknownProject):
		return fail(proto.CodeUnknownProject, err.Error())
	}
	return err
}

func numbered(b Board, number int64) (proto.Ticket, error) {
	all, _ := b.Snapshot()
	i := slices.IndexFunc(all, func(t proto.Ticket) bool { return number > 0 && t.Number == number })
	if i < 0 {
		return proto.Ticket{}, fail(orch.CodeNotFound, fmt.Sprintf("No ticket has the number %d", number))
	}
	return all[i], nil
}

// ticketActor names the calling agent in a ticket's comments and activity.
func ticketActor(c *Call) string {
	for _, k := range c.Host.Agents() {
		if k.ID == c.Caller.Provider && k.Name != "" {
			return k.Name
		}
	}
	return c.Caller.Provider
}

// namedProject is the path of the Project called name, or at that path.
func namedProject(f registry.File, name string) (string, error) {
	if filepath.IsAbs(name) {
		if p, ok := worktree.Resolve(f, name); ok {
			return p, nil
		}
	}
	var found, names []string
	for _, p := range f.Projects {
		names = append(names, f.Name(p))
		if strings.EqualFold(f.Name(p), strings.TrimSpace(name)) {
			found = append(found, p)
		}
	}
	switch len(found) {
	case 0:
		return "", fail(proto.CodeUnknownProject, fmt.Sprintf("No project is called %q. Projects: %s", name, strings.Join(names, ", ")))
	case 1:
		return found[0], nil
	}
	return "", fail(orch.CodeInvalid, fmt.Sprintf("Several projects are called %q; give the path of one: %s", name, strings.Join(found, ", ")))
}

type ticketView struct {
	Number   int64    `json:"number"`
	Title    string   `json:"title"`
	Column   string   `json:"column"`
	Status   string   `json:"status,omitempty"`
	Why      string   `json:"why,omitempty"`
	Project  string   `json:"project"`
	Agent    string   `json:"agent"`
	Base     string   `json:"base,omitempty"`
	Priority int      `json:"priority,omitempty"`
	Labels   []string `json:"labels,omitempty"`
	ThreadID string   `json:"threadId,omitempty"`
	Link     string   `json:"link,omitempty"`
}

func viewTicket(f registry.File, t proto.Ticket) ticketView {
	v := ticketView{Number: t.Number, Title: t.Title, Column: t.Column(), Why: t.Why, Project: filepath.Base(t.Folder), Agent: t.Provider, Base: t.Base, Priority: t.Priority, Labels: t.Labels}
	if p, ok := worktree.Resolve(f, t.Folder); ok {
		v.Project = f.Name(p)
	}
	if t.State == proto.TicketLive {
		v.Status = t.Status
	}
	if t.AgentID != "" {
		v.ThreadID, v.Link = t.AgentID, Link(t.AgentID)
	}
	return v
}

func ticketList(ctx context.Context, c *Call) (any, error) {
	var p struct {
		Project     string `json:"project"`
		AllProjects bool   `json:"allProjects"`
		Column      string `json:"column"`
		Query       string `json:"query"`
		Closed      bool   `json:"closed"`
	}
	if err := c.args(&p); err != nil {
		return nil, err
	}
	b, err := tickets(c)
	if err != nil {
		return nil, err
	}
	f := c.Host.ProjectFile()
	project := ""
	switch {
	case p.Project != "":
		if project, err = namedProject(f, p.Project); err != nil {
			return nil, err
		}
	case !p.AllProjects:
		// A session outside every project lists them all.
		project, _ = worktree.Resolve(f, cmp.Or(c.Caller.Tree, c.Caller.Cwd))
	}
	scope := "all projects"
	if project != "" {
		scope = f.Name(project)
	}
	labels, err := b.Labels()
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, l := range labels {
		names = append(names, l.Name)
	}
	all, limit := b.Snapshot()
	query := strings.ToLower(strings.TrimSpace(p.Query))
	found, total := []ticketView{}, 0
	for _, t := range all {
		if p.Column != "" && t.Column() != p.Column || p.Column == "" && !p.Closed && t.State == proto.TicketClosed {
			continue
		}
		if project != "" {
			if in, _ := worktree.Resolve(f, t.Folder); in != project {
				continue
			}
		}
		if !strings.Contains(strings.ToLower(t.Title+"\n"+t.Prompt), query) {
			continue
		}
		if total++; len(found) < ticketsListed {
			found = append(found, viewTicket(f, t))
		}
	}
	return map[string]any{"project": scope, "tickets": found, "total": total, "labels": names, "runAtOnce": limit}, nil
}

func ticketRead(ctx context.Context, c *Call) (any, error) {
	var p struct {
		Number int64 `json:"number"`
	}
	if err := c.args(&p); err != nil {
		return nil, err
	}
	b, err := tickets(c)
	if err != nil {
		return nil, err
	}
	t, err := numbered(b, p.Number)
	if err != nil {
		return nil, err
	}
	comments, err := b.Comments(t.ID)
	if err != nil {
		return nil, err
	}
	events, err := b.Events(t.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ticket": viewTicket(c.Host.ProjectFile(), t), "prompt": t.Prompt, "worktree": t.Worktree, "comments": comments, "activity": events}, nil
}

// runAccess is the access t was set to run with; settings is the agent's own.
func runAccess(t proto.Ticket) string {
	if t.Run == nil {
		return "settings"
	}
	return cmp.Or(t.Run.Access, "settings")
}

// ticketCeiling refuses a ticket set to run with more access than the caller has.
func ticketCeiling(c *Call, t proto.Ticket) error {
	if access := runAccess(t); orch.Broader(access, c.Caller.Access) {
		return fail(orch.CodeForbidden, fmt.Sprintf("Ticket %d runs with %s access, broader than this session's %s", t.Number, access, c.Caller.Access))
	}
	return nil
}

// startRun is the launch t starts with when the caller starts it. An agent's own settings may allow more than the
// caller has, so only a Full access caller leaves a ticket on them.
func startRun(c *Call, t proto.Ticket) (*proto.TicketRun, error) {
	if err := ticketCeiling(c, t); err != nil {
		return nil, err
	}
	run := proto.TicketRun{}
	if t.Run != nil {
		run = *t.Run
	}
	kinds := c.Host.Agents()
	i := slices.IndexFunc(kinds, func(k AgentKind) bool { return k.ID == t.Provider })
	if i < 0 {
		return nil, fail(orch.CodeInvalid, "Unknown agent "+t.Provider)
	}
	access, _, err := orch.Access(c.Caller.Access, orch.AgentInfo{Known: true, Access: kinds[i].Access, NeverAsks: kinds[i].NeverAsks})
	if err != nil {
		return nil, err
	}
	if runAccess(t) == "settings" && c.Caller.Access != "full" {
		run.Access = access
	}
	return &run, nil
}

func ticketSave(ctx context.Context, c *Call) (any, error) {
	var p struct {
		Number   int64     `json:"number"`
		Title    *string   `json:"title"`
		Prompt   *string   `json:"prompt"`
		Project  *string   `json:"project"`
		Agent    *string   `json:"agent"`
		Base     *string   `json:"base"`
		Priority *int      `json:"priority"`
		Labels   *[]string `json:"labels"`
		Start    bool      `json:"start"`
	}
	if err := c.args(&p); err != nil {
		return nil, err
	}
	b, err := tickets(c)
	if err != nil {
		return nil, err
	}
	f := c.Host.ProjectFile()
	var was proto.Ticket
	if p.Number != 0 {
		if was, err = numbered(b, p.Number); err != nil {
			return nil, err
		}
	}
	t := was
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	set(&t.Title, p.Title)
	set(&t.Prompt, p.Prompt)
	set(&t.Provider, p.Agent)
	set(&t.Base, p.Base)
	if p.Priority != nil {
		t.Priority = *p.Priority
	}
	if p.Labels != nil {
		if t.Labels, err = boardLabels(b, *p.Labels); err != nil {
			return nil, err
		}
	}
	if t.ID == "" {
		t.Title = cmp.Or(t.Title, clip(firstLine(t.Prompt), proto.MaxTicketTitle-1))
		t.Provider = cmp.Or(t.Provider, c.Caller.Provider)
	}
	switch {
	case p.Project != nil:
		if t.Folder, err = namedProject(f, *p.Project); err != nil {
			return nil, err
		}
	case t.ID == "":
		folder, ok := worktree.Resolve(f, cmp.Or(c.Caller.Tree, c.Caller.Cwd))
		if !ok {
			return nil, fail(proto.CodeUnknownProject, "This session isn't in a project; give project")
		}
		t.Folder = folder
	}
	if t.Folder != was.Folder && c.Host.OutsideGit(t.Folder) {
		return nil, fail(orch.CodeInvalid, "Only a git repository can hold tickets, and "+f.Name(t.Folder)+" isn't one")
	}
	if !t.Valid() {
		return nil, fail(orch.CodeInvalid, fmt.Sprintf("A ticket needs a prompt, a known agent, a title of at most %d characters, a priority of 0 to %d and labels of at most %d characters, each once", proto.MaxTicketTitle, proto.MaxTicketPriority, proto.MaxLabel))
	}
	now := time.Now()
	started := was.State == proto.TicketLive || was.State == proto.TicketClosed
	if was.ID != "" && !started {
		if err := ticketCeiling(c, was); err != nil {
			return nil, err
		}
		// It starts by itself, with an access no one checks against the caller's again.
		if was.State == proto.TicketQueued && c.Caller.Access != "full" {
			return nil, fail(orch.CodeConflict, "This ticket is about to start. Put it back in To do with zoes_ticket_set, then edit it")
		}
	}
	if started && p.Start {
		return nil, fail(orch.CodeConflict, "This ticket has already started; zoes_ticket_set starts one again once its session has ended")
	}
	var expected *int64
	switch {
	case p.Start:
		if t.Folder != was.Folder || t.Provider != was.Provider || t.Base != was.Base {
			t.Run = nil
		}
		if t.Run, err = startRun(c, t); err != nil {
			return nil, err
		}
	default:
		t.Run = nil
		if was.ID != "" && !started {
			expected = &was.ChangedAt
		}
	}
	saved, err := b.SaveIfUnchanged(t, p.Start, expected, now)
	if err != nil {
		return nil, ticketFailure(err)
	}
	if err := keepLabels(b, saved.Labels, now); err != nil {
		return nil, err
	}
	if was.ID != "" {
		if saved.Title != was.Title {
			if err := b.Log(saved.ID, ticketActor(c), proto.EventRenamed, saved.Title, now); err != nil {
				return nil, err
			}
		}
		if saved.Prompt != was.Prompt {
			if err := b.Log(saved.ID, ticketActor(c), proto.EventDescribed, "", now); err != nil {
				return nil, err
			}
		}
	}
	return viewTicket(f, saved), nil
}

// boardLabels is names as the Board already spells them, whatever their case, each once.
func boardLabels(b Board, names []string) ([]string, error) {
	had, err := b.Labels()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		if i := slices.IndexFunc(had, func(l proto.BoardLabel) bool { return strings.EqualFold(l.Name, name) }); i >= 0 {
			name = had[i].Name
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, nil
}

// keepLabels puts the labels a ticket was given on the Board's list, which holds their colors.
func keepLabels(b Board, labels []string, now time.Time) error {
	if len(labels) == 0 {
		return nil
	}
	had, err := b.Labels()
	if err != nil {
		return err
	}
	for _, name := range labels {
		if slices.ContainsFunc(had, func(l proto.BoardLabel) bool { return l.Name == name }) {
			continue
		}
		if err := b.AddLabel(name, now); err != nil {
			return ticketFailure(err)
		}
	}
	return nil
}

type ticketResult struct {
	Number  int64  `json:"number"`
	Title   string `json:"title,omitempty"`
	Changed bool   `json:"changed"`
	Column  string `json:"column,omitempty"`
	Why     string `json:"why,omitempty"`
}

func ticketSet(ctx context.Context, c *Call) (any, error) {
	var p struct {
		Numbers       []int64 `json:"numbers"`
		Action        string  `json:"action"`
		IncludeActive bool    `json:"includeActive"`
	}
	if err := c.args(&p); err != nil {
		return nil, err
	}
	if len(p.Numbers) == 0 {
		return nil, fail(orch.CodeInvalid, "Give the numbers of the tickets to change")
	}
	if !slices.Contains([]string{"start", "todo", "done", "close", "reopen"}, p.Action) {
		return nil, fail(orch.CodeInvalid, "action is start, todo, done, close or reopen")
	}
	b, err := tickets(c)
	if err != nil {
		return nil, err
	}
	out, changed, seen := []ticketResult{}, 0, map[int64]bool{}
	for _, n := range p.Numbers {
		if seen[n] {
			continue
		}
		seen[n] = true
		t, err := numbered(b, n)
		if err == nil {
			err = setTicket(c, b, t, p.Action, p.IncludeActive, time.Now())
		}
		r := ticketResult{Number: n, Title: t.Title, Changed: err == nil}
		if err != nil {
			r.Why = orch.AsFailure(err).Message
		} else {
			changed++
		}
		if now, ok := b.Ticket(t.ID); ok {
			r.Column = now.Column()
		}
		out = append(out, r)
	}
	return map[string]any{"action": p.Action, "changed": changed, "skipped": len(out) - changed, "tickets": out}, nil
}

func setTicket(c *Call, b Board, t proto.Ticket, action string, includeActive bool, now time.Time) error {
	if t.HoldsSlot() && !includeActive && action != "start" {
		return fail(orch.CodeConflict, "Its agent is still "+map[string]string{proto.TicketStarting: "starting", proto.TicketWorking: "working", proto.TicketNeedsYou: "waiting on the user"}[t.Status])
	}
	switch action {
	case "start":
		run, err := startRun(c, t)
		if err != nil {
			return err
		}
		if t.State == proto.TicketQueued {
			return fail(orch.CodeConflict, "It is already queued")
		}
		if t.State == proto.TicketClosed {
			return fail(orch.CodeConflict, "It is closed; reopen it first")
		}
		t.Run = run
		if _, err = b.SaveIfUnchanged(t, true, nil, now); errors.Is(err, board.ErrStarted) {
			return fail(orch.CodeConflict, "It has already started")
		}
		return ticketFailure(err)
	case "todo", "done":
		if t.State == proto.TicketClosed {
			return fail(orch.CodeConflict, "It is closed already")
		}
		// A ticket nobody has seen since its turn ended is in Done only until then, so done still picks it.
		if t.Picked == action || action == "todo" && t.Column() == action {
			return fail(orch.CodeConflict, "It is there already")
		}
		if err := b.Pick(t.ID, action, now); err != nil {
			return ticketFailure(err)
		}
		return b.Log(t.ID, ticketActor(c), proto.EventMoved, action, now)
	case "close":
		if t.State == proto.TicketClosed {
			return fail(orch.CodeConflict, "It is closed already")
		}
		if err := b.Close(t.ID, proto.ClosedByUser, now); err != nil {
			return ticketFailure(err)
		}
		return b.Log(t.ID, ticketActor(c), proto.EventMoved, proto.TicketClosed, now)
	}
	return reopenTicket(c, b, t, now)
}

// reopenTicket brings t back; one closed while queued starts by itself again, so it answers to the caller's access.
func reopenTicket(c *Call, b Board, t proto.Ticket, now time.Time) error {
	if t.CloseFrom == proto.TicketQueued {
		if _, err := startRun(c, t); err != nil {
			return err
		}
	}
	err := b.Reopen(t.ID, now)
	if errors.Is(err, board.ErrBusy) {
		return fail(orch.CodeConflict, "It can't come back: it isn't closed, its pull request merged, or its worktree is gone")
	}
	return ticketFailure(err)
}

func ticketComment(ctx context.Context, c *Call) (any, error) {
	var p struct {
		Number int64  `json:"number"`
		Text   string `json:"text"`
	}
	if err := c.args(&p); err != nil {
		return nil, err
	}
	b, err := tickets(c)
	if err != nil {
		return nil, err
	}
	t, err := numbered(b, p.Number)
	if err != nil {
		return nil, err
	}
	if text := strings.TrimSpace(p.Text); text == "" || len(text) > proto.MaxTicketComment {
		return nil, fail(orch.CodeInvalid, fmt.Sprintf("A comment needs text of at most %d bytes", proto.MaxTicketComment))
	}
	if err := b.Comment(t.ID, terminal.NewID(), ticketActor(c), p.Text, nil, time.Now()); err != nil {
		return nil, ticketFailure(err)
	}
	return map[string]any{"number": t.Number, "commented": true}, nil
}
