package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/agent"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/proto/prototest"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Ownership (Q2, engine-design.md 5.5), on real turns, helpers and jobs of
// the fake model.

func TestFolderSwitchKeepsOwnedWork(t *testing.T) {
	for _, otherStays := range []bool{true, false} {
		t.Run(fmt.Sprintf("other_stays_%t", otherStays), func(t *testing.T) {
			r := newLiveRig(t)
			r.b.appOpen = func() bool { return true }
			a, other := newClientID(t), newClientID(t)
			p := r.project(t)
			ws := r.open(t, p, a)
			if otherStays {
				r.open(t, p, other)
			}
			chat := r.chat(t, ws, "Keeps working")
			helper, _ := r.spawnWork(t, ws, a, chat, "switch")
			require.NoError(t, r.b.RetireClientKeepWork(a))
			if !otherStays {
				r.open(t, p, other)
			}
			// Ordinary departure cleanup stops this held reply and its helper
			// before this interval; returning must not queue that cleanup.
			time.Sleep(300 * time.Millisecond)
			require.Equal(t, 1, r.model.heldNow("switch"), "the reply keeps running")
			require.Equal(t, 1, r.model.heldNow("switch-helper"), "the helper keeps running")
			require.NotEmpty(t, agent.SessionBackgroundProcesses(chat), "the job keeps running")
			ws.live.mu.Lock()
			pending := slices.Clone(ws.live.pendingQ2)
			ws.live.mu.Unlock()
			require.Empty(t, pending, "no delayed departure cleanup")
			task, ok := sessionTask(chat, helper.Name)
			require.True(t, ok)
			require.Equal(t, agent.TaskRunning, task.Status)

			// The first app to join after the switch takes the work over:
			// its ordinary departure, with another app staying, stops it.
			adopter := other
			if otherStays {
				adopter = newClientID(t)
				r.open(t, p, adopter)
			} else {
				r.open(t, p, newClientID(t))
			}
			require.NoError(t, r.b.RetireClient(adopter))
			r.model.waitHeld(t, "switch", 0)
			r.model.waitHeld(t, "switch-helper", 0)
		})
	}
}

func TestFolderSwitchDuringFormAnswer(t *testing.T) {
	r := newLiveRig(t)
	project := r.project(t)
	viewer, other := newClientID(t), newClientID(t)
	ws := r.open(t, project, viewer, other)
	chat := r.chat(t, ws, "Form answer")
	r.view(t, ws, viewer, chat)
	r.send(t, ws, viewer, chat, "", "live:ask:folder")
	ws.runWG.Wait()
	form, err := r.b.PendingQuestion(t.Context(), ws.ID, chat)
	require.NoError(t, err)

	// Hold the chat's database connection so the submitted answer waits
	// between closing the form and starting the agent's next turn.
	pool, err := db.Connect(t.Context(), project.dataDir)
	require.NoError(t, err)
	defer db.Release(project.dataDir)
	conn, err := pool.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	done := watchRunCompletions(t, ws)
	waits := pool.Stats().WaitCount
	ok, err := r.b.AnswerQuestion(ws.ID, proto.QuestionAnswer{
		BatchRequestID: form.ID,
		Responses:      []proto.QuestionResponse{{QuestionID: form.Questions[0].ID, FillInText: "Orchard"}},
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Eventually(t, func() bool { return pool.Stats().WaitCount > waits }, 5*time.Second, 10*time.Millisecond,
		"the answer is waiting to be saved")
	leaveErr := r.b.RetireClientIfIdle(viewer)
	require.NoError(t, conn.Close())
	require.ErrorIs(t, leaveErr, ErrWorkspaceBusy)

	reply := done.wait(t, "")
	require.Empty(t, reply.Error)
	require.Equal(t, chat, reply.SessionID)
	require.Equal(t, 1, r.model.noticeCount(), "the agent receives one follow-up")
	require.Eventually(t, func() bool { return !workspaceWorking(ws) }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, r.b.RetireClientIfIdle(viewer))
	require.NoError(t, r.b.RetireClientIfIdle(other))
	reopened := r.open(t, project, newClientID(t))
	msgs, err := r.b.ListSessionMessages(t.Context(), reopened.ID, chat)
	require.NoError(t, err)
	var answers int
	for _, msg := range msgs {
		if msg.Role == message.User && strings.Contains(msg.Content().Text, "Orchard") {
			require.False(t, msg.Content().PendingQuestion)
			answers++
		}
	}
	require.Equal(t, 1, answers, "the reopened chat contains the delivered answer once")
}

// completions collects a workspace's RunComplete events by submission ID.
type completions struct {
	mu   sync.Mutex
	byID map[string][]notify.RunComplete
}

func watchRunCompletions(t *testing.T, ws *Workspace) *completions {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &completions{byID: map[string][]notify.RunComplete{}}
	events := ws.RunCompletions().Subscribe(ctx)
	go func() {
		for ev := range events {
			c.mu.Lock()
			c.byID[ev.Payload.SubmissionID] = append(c.byID[ev.Payload.SubmissionID], ev.Payload)
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *completions) of(id string) []notify.RunComplete {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.byID[id])
}

// wait waits for the RunComplete of submission id.
func (c *completions) wait(t *testing.T, id string) notify.RunComplete {
	t.Helper()
	require.Eventually(t, func() bool { return len(c.of(id)) > 0 }, 20*time.Second, 10*time.Millisecond,
		"no RunComplete for %s", id)
	return c.of(id)[0]
}

// requireQueued waits until submission id waits in chat's queue.
func requireQueued(t *testing.T, ws *Workspace, chat, id string) {
	t.Helper()
	require.Eventually(t, func() bool { return slices.Contains(queuedIDs(ws.coordinator(), chat), id) },
		10*time.Second, 10*time.Millisecond, "%s must wait in the queue", id)
}

// savedWork is an entry of tasks.json or background-jobs.json.
type savedWork struct {
	ID          string    `json:"id"`
	ChildID     string    `json:"child_id"`
	SessionID   string    `json:"session_id"`
	Owner       int       `json:"owner"`
	Interrupted time.Time `json:"interrupted"`
}

// savedEntry reads the entry id of a project's saved helpers or jobs.
func savedEntry(t *testing.T, p liveProject, file, id string) (savedWork, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(p.dataDir, file))
	if errors.Is(err, os.ErrNotExist) {
		return savedWork{}, false
	}
	require.NoError(t, err)
	var saved []savedWork
	if json.Unmarshal(data, &saved) != nil {
		return savedWork{}, false // caught mid-write; the caller polls
	}
	for _, s := range saved {
		if s.ID == id {
			return s, true
		}
	}
	return savedWork{}, false
}

// requireReleased waits until the saved entry id is interrupted and owned
// by no Crush, so the next resume takes it.
func requireReleased(t *testing.T, p liveProject, file, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		s, ok := savedEntry(t, p, file, id)
		return ok && s.Owner == 0 && !s.Interrupted.IsZero()
	}, 20*time.Second, 20*time.Millisecond, "%s must be saved interrupted with owner 0 in %s", id, file)
}

// promptsOf lists the submission IDs liveState holds for app.
func promptsOf(ws *Workspace, app string) []string {
	ws.live.mu.Lock()
	defer ws.live.mu.Unlock()
	var out []string
	for id, p := range ws.live.prompts {
		if p.client == app {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (r *liveRig) view(t *testing.T, ws *Workspace, app, chat string) {
	t.Helper()
	require.NoError(t, r.b.SetCurrentSession(context.Background(), ws.ID, app, chat))
}

// TestQ2ReconnectWithinGraceKeepsRun: a stream that drops and comes back
// within the grace stops nothing: the reattach ends the grace, and no Q2
// waits for the app.
func TestQ2ReconnectWithinGraceKeepsRun(t *testing.T) {
	r := newLiveRig(t)
	r.b.SetDetachGrace(time.Hour)
	a, other := newClientID(t), newClientID(t)
	ws := r.open(t, r.project(t), a, other)
	c := r.chat(t, ws, "C")
	r.hold(t, ws, a, c, "a1")

	r.b.DetachClient(ws.ID, a)
	require.NoError(t, r.b.AttachClient(ws.ID, a))

	ws.clientsMu.Lock()
	cs, ok := ws.clients[a]
	require.True(t, ok, "the app keeps its claim")
	require.Nil(t, cs.holdTimer, "the reattach ends the grace")
	ws.clientsMu.Unlock()
	ws.live.mu.Lock()
	require.Empty(t, ws.live.pendingQ2, "no Q2 waits for the app")
	ws.live.mu.Unlock()
	require.Equal(t, 1, r.model.heldNow("a1"), "the run never stops")
	require.Equal(t, 1, r.model.callsOf("a1"), "and never restarts")
	require.True(t, ws.coordinator().IsSessionBusy(c))
	require.Equal(t, []string{"a1"}, promptsOf(ws, a))
}

// TestQ2DropPastGraceStopsUnviewedWork: past the grace, all of the leaving
// app's work in a chat nobody views stops, and another app's work does not.
func TestQ2DropPastGraceStopsUnviewedWork(t *testing.T) {
	r := newLiveRig(t)
	r.b.SetDetachGrace(50 * time.Millisecond)
	a, bApp := newClientID(t), newClientID(t)
	p := r.project(t)
	ws := r.open(t, p, a, bApp)
	c, d := r.chat(t, ws, "C"), r.chat(t, ws, "D")
	r.view(t, ws, bApp, d)
	done := watchRunCompletions(t, ws)

	helperA, jobA := r.spawnWork(t, ws, a, c, "a1")
	r.send(t, ws, a, c, "a2", "live:hold:a2")
	requireQueued(t, ws, c, "a2")
	helperB, jobB := r.spawnWork(t, ws, bApp, d, "b1")

	r.b.DetachClient(ws.ID, a)
	r.model.waitHeld(t, "a1", 0)
	r.model.waitHeld(t, "a1-helper", 0)
	require.True(t, done.wait(t, "a2").Cancelled, "A's queued prompt is dropped with a cancelled RunComplete")
	require.Eventually(t, func() bool { return len(agent.SessionBackgroundProcesses(c)) == 0 },
		20*time.Second, 20*time.Millisecond, "A's job is killed")
	requireReleased(t, p, "tasks.json", helperA.ID)
	requireReleased(t, p, "background-jobs.json", jobA.JobID)
	require.Eventually(t, func() bool { return !ws.coordinator().IsSessionBusy(c) }, 10*time.Second, 10*time.Millisecond)

	time.Sleep(300 * time.Millisecond)
	require.Zero(t, r.model.noticeCount(), "neither the helper's end nor the job's started a turn")
	require.Zero(t, r.model.callsOf("a2"), "A's queued prompt never ran")
	require.Empty(t, promptsOf(ws, a))

	require.Equal(t, 1, r.model.heldNow("b1"), "B's turn runs on")
	require.Equal(t, 1, r.model.heldNow("b1-helper"), "B's helper runs on")
	task, ok := sessionTask(d, helperB.Name)
	require.True(t, ok)
	require.Equal(t, agent.TaskRunning, task.Status)
	jobs := agent.SessionBackgroundProcesses(d)
	require.Len(t, jobs, 1)
	require.Equal(t, jobB.JobID, jobs[0].JobID, "B's job runs on")
}

// TestQ2QueuedPromptsOfOtherOpenAppSurvive: the leaving app's turn and
// queued prompt stop; another open app's prompt queued between them runs
// next.
func TestQ2QueuedPromptsOfOtherOpenAppSurvive(t *testing.T) {
	r := newLiveRig(t)
	a, bApp := newClientID(t), newClientID(t)
	ws := r.open(t, r.project(t), a, bApp)
	c, d := r.chat(t, ws, "C"), r.chat(t, ws, "D")
	r.view(t, ws, bApp, d)
	done := watchRunCompletions(t, ws)

	r.hold(t, ws, a, c, "a1")
	r.send(t, ws, bApp, c, "b1", "live:hold:b1")
	requireQueued(t, ws, c, "b1")
	r.send(t, ws, a, c, "a2", "live:hold:a2")
	requireQueued(t, ws, c, "a2")

	require.NoError(t, r.b.RetireClient(a))

	require.True(t, done.wait(t, "a2").Cancelled, "A's queued prompt is dropped")
	r.model.waitHeld(t, "a1", 0)
	r.model.waitHeld(t, "b1", 1)
	require.Zero(t, r.model.callsOf("a2"))
	require.Empty(t, done.of("b1"), "B's prompt is not cancelled")
}

// TestQ2TurnOfOtherOpenAppKeepsRunning: a turn another open app started
// keeps running when the app that queued behind it leaves, even with nobody
// viewing the chat.
func TestQ2TurnOfOtherOpenAppKeepsRunning(t *testing.T) {
	r := newLiveRig(t)
	a, bApp := newClientID(t), newClientID(t)
	ws := r.open(t, r.project(t), a, bApp)
	c := r.chat(t, ws, "C")
	done := watchRunCompletions(t, ws)

	r.hold(t, ws, bApp, c, "b1")
	r.send(t, ws, a, c, "a1", "live:hold:a1")
	requireQueued(t, ws, c, "a1")

	require.NoError(t, r.b.RetireClient(a))

	require.True(t, done.wait(t, "a1").Cancelled, "only A's prompt is dropped")
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 1, r.model.heldNow("b1"), "B's turn keeps running")
	require.Equal(t, 1, r.model.callsOf("b1"))
	require.True(t, ws.coordinator().IsSessionBusy(c))
	require.Empty(t, done.of("b1"))
	require.Zero(t, r.model.callsOf("a1"))
}

// TestEveryPromptGetsSubmissionID: a prompt sent without a submission ID is
// stored under a new UUID, and its RunComplete removes it.
func TestEveryPromptGetsSubmissionID(t *testing.T) {
	r := newLiveRig(t)
	a := newClientID(t)
	ws := r.open(t, r.project(t), a)
	c := r.chat(t, ws, "C")
	done := watchRunCompletions(t, ws)

	r.send(t, ws, a, c, "", "live:hold:x1")
	r.model.waitHeld(t, "x1", 1)
	ids := promptsOf(ws, a)
	require.Len(t, ids, 1)
	_, err := uuid.Parse(ids[0])
	require.NoError(t, err, "the prompt is stored under a new UUID")
	ws.live.mu.Lock()
	stored := ws.live.prompts[ids[0]]
	ws.live.mu.Unlock()
	require.Equal(t, c, stored.sessionID)

	require.NoError(t, r.b.CancelSession(ws.ID, c))
	rc := done.wait(t, ids[0])
	require.Equal(t, c, rc.SessionID, "its RunComplete carries the new ID")
	require.Eventually(t, func() bool { return len(promptsOf(ws, a)) == 0 }, 10*time.Second, 10*time.Millisecond,
		"its RunComplete removes it")

	// A prompt with its own ID keeps it, and goes at its end too.
	r.send(t, ws, a, c, "mine-1", "Say hello.")
	require.Empty(t, done.wait(t, "mine-1").Error)
	require.Eventually(t, func() bool { return len(promptsOf(ws, a)) == 0 }, 10*time.Second, 10*time.Millisecond)
}

// TestQ2KeepsWorkAnotherAppViews: when another app views the chat, the
// leaving app's work keeps going under that app; when that app leaves last,
// teardown stops everything as before.
func TestQ2KeepsWorkAnotherAppViews(t *testing.T) {
	r := newLiveRig(t)
	a, bApp := newClientID(t), newClientID(t)
	p := r.project(t)
	ws := r.open(t, p, a, bApp)
	c := r.chat(t, ws, "C")
	r.view(t, ws, bApp, c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var taskMu sync.Mutex
	var taskEvents []agent.Task
	go func() {
		for ev := range ws.Events(ctx) {
			if te, ok := ev.Payload.(pubsub.Event[agent.Task]); ok {
				taskMu.Lock()
				taskEvents = append(taskEvents, te.Payload)
				taskMu.Unlock()
			}
		}
	}()

	helper, job := r.spawnWork(t, ws, a, c, "a1")
	r.send(t, ws, a, c, "a2", "live:hold:a2")
	requireQueued(t, ws, c, "a2")

	require.NoError(t, r.b.RetireClient(a))

	require.Eventually(t, func() bool {
		task, ok := sessionTask(c, helper.Name)
		return ok && task.StartedBy == bApp
	}, 10*time.Second, 10*time.Millisecond, "the helper's owner becomes B")
	require.Eventually(t, func() bool {
		taskMu.Lock()
		defer taskMu.Unlock()
		return slices.ContainsFunc(taskEvents, func(task agent.Task) bool {
			return task.ID == helper.ID && task.StartedBy == bApp
		})
	}, 10*time.Second, 10*time.Millisecond, "a helper event shows started_by = B")
	require.Eventually(t, func() bool { return slices.Equal(promptsOf(ws, bApp), []string{"a1", "a2"}) },
		10*time.Second, 10*time.Millisecond, "A's prompts become B's")
	ws.live.mu.Lock()
	require.Equal(t, bApp, ws.live.owners[workKey{kind: agent.WorkHelper, id: helper.ID}])
	require.Equal(t, bApp, ws.live.owners[jobKey(job)])
	ws.live.mu.Unlock()
	jobs, err := r.b.ListJobs(ws.ID, c)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, bApp, jobs[0].StartedBy)

	require.Equal(t, 1, r.model.heldNow("a1"), "the turn keeps going")
	require.Equal(t, 1, r.model.heldNow("a1-helper"), "the helper keeps going")
	requireQueued(t, ws, c, "a2")

	// B leaves last: teardown stops it all, as before.
	require.NoError(t, r.b.RetireClient(bApp))
	r.model.waitHeld(t, "a1", 0)
	r.model.waitHeld(t, "a1-helper", 0)
	requireReleased(t, p, "tasks.json", helper.ID)
	requireReleased(t, p, "background-jobs.json", job.JobID)
}

// TestQ2RetireActsAtOnce: a retired app's work stops without waiting for
// the detach grace.
func TestQ2RetireActsAtOnce(t *testing.T) {
	r := newLiveRig(t)
	r.b.SetDetachGrace(time.Minute)
	a, other := newClientID(t), newClientID(t)
	ws := r.open(t, r.project(t), a, other)
	c := r.chat(t, ws, "C")
	r.hold(t, ws, a, c, "a1")

	r.b.DetachClient(ws.ID, a)
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 1, r.model.heldNow("a1"), "inside the grace nothing stops")

	start := time.Now()
	require.NoError(t, r.b.RetireClient(a))
	r.model.waitHeld(t, "a1", 0)
	require.Less(t, time.Since(start), 20*time.Second, "the retire acts at once, not after the minute of grace")
}

// TestQ2DetachWithZeroGrace: with no grace, the last stream's drop ends the
// claim at once (expired), or released after an explicit release, and Q2
// stops the app's unviewed work.
func TestQ2DetachWithZeroGrace(t *testing.T) {
	r := newLiveRig(t)
	r.b.SetDetachGrace(0)
	a, a2, other := newClientID(t), newClientID(t), newClientID(t)
	ws := r.open(t, r.project(t), a, a2, other)
	c1, c2 := r.chat(t, ws, "C1"), r.chat(t, ws, "C2")
	r.hold(t, ws, a, c1, "a1")
	r.hold(t, ws, a2, c2, "a2")
	var goneMu sync.Mutex
	gone := map[string][]GoneReason{}
	ws.live.mu.Lock()
	ws.live.onGone = func(clientID string, reason GoneReason, _ bool) {
		goneMu.Lock()
		gone[clientID] = append(gone[clientID], reason)
		goneMu.Unlock()
	}
	ws.live.mu.Unlock()
	left := func(app string, reason GoneReason) bool {
		goneMu.Lock()
		defer goneMu.Unlock()
		return slices.Contains(gone[app], reason)
	}

	r.b.DetachClient(ws.ID, a)
	r.model.waitHeld(t, "a1", 0)
	require.True(t, left(a, GoneExpired), "the drop fires gone(expired)")

	require.NoError(t, r.b.DeleteWorkspace(ws.ID, a2))
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, r.model.heldNow("a2"), "a release while a stream is open stops nothing yet")
	r.b.DetachClient(ws.ID, a2)
	r.model.waitHeld(t, "a2", 0)
	require.True(t, left(a2, GoneReleased), "after a release the drop fires gone(released)")
}

// TestQ2WhenTeardownAborts: the last app leaves, so a teardown is
// attempted, but another app joins before it runs and it aborts. The
// leaver's work gets Q2 all the same instead of running on with no owner:
// its turn stops, and its helper stops and stays saved, released, so the
// app that joined takes it over once it starts its agent (Q1).
func TestQ2WhenTeardownAborts(t *testing.T) {
	r := newLiveRig(t)
	a, joiner := newClientID(t), newClientID(t)
	p := r.project(t)
	ws := r.open(t, p, a)
	c := r.chat(t, ws, "C")
	helper := r.spawnHelper(t, ws, a, c, "a1")

	// The join runs on a's departure path, as the last app, after its gone
	// hooks began and before the teardown they lead to takes the backend's
	// lock: the window in which a join aborts that teardown.
	var fired atomic.Bool
	ws.live.mu.Lock()
	ws.live.onGone = func(clientID string, _ GoneReason, last bool) {
		if clientID != a || !last || !fired.CompareAndSwap(false, true) {
			return
		}
		joined, _, err := r.b.CreateWorkspace(prototest.CreateRequest(proto.Workspace{
			Path: p.dir, DataDir: p.dataDir, ClientID: joiner, YOLO: true,
		}))
		require.NoError(t, err)
		require.Same(t, ws, joined, "the join lands before the teardown")
	}
	ws.live.mu.Unlock()
	require.NoError(t, r.b.RetireClient(a))

	got, err := r.b.GetWorkspace(ws.ID)
	require.NoError(t, err, "the teardown aborted")
	require.Same(t, ws, got)
	r.model.waitHeld(t, "a1", 0)
	r.model.waitHeld(t, "a1-helper", 0)
	requireReleased(t, p, "tasks.json", helper.ID)
	// The prompt's entry goes at its RunComplete, just after the turn ends.
	require.Eventually(t, func() bool { return len(promptsOf(ws, a)) == 0 }, 10*time.Second, 10*time.Millisecond)

	require.NoError(t, r.b.AttachClient(ws.ID, joiner))
	require.NoError(t, r.b.InitAgent(context.Background(), ws.ID, joiner, true))
	r.model.waitHeld(t, "a1-helper", 1)
	task, ok := sessionTask(c, helper.Name)
	require.True(t, ok)
	require.Equal(t, agent.TaskRunning, task.Status)
	require.Equal(t, joiner, task.StartedBy, "the app that joined owns it")
}

// TestQ2RunsAtJoinAfterLastLeave: the last app's Q2 waits while the
// teardown that follows may still go ahead, and an app that joins before
// that teardown runs it. (The claim ends here without the teardown, as if
// the teardown had not taken the backend's lock yet.)
func TestQ2RunsAtJoinAfterLastLeave(t *testing.T) {
	r := newLiveRig(t)
	a, joiner := newClientID(t), newClientID(t)
	p := r.project(t)
	ws := r.open(t, p, a)
	c := r.chat(t, ws, "C")
	helper := r.spawnHelper(t, ws, a, c, "a1")

	ws.clientsMu.Lock()
	delete(ws.clients, a)
	ws.clientsMu.Unlock()
	r.b.clientGone(ws, a, GoneRetired, true)
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 1, r.model.heldNow("a1"), "no Q2 yet: a teardown that goes ahead stops the work itself")
	require.Equal(t, 1, r.model.heldNow("a1-helper"))
	s, ok := savedEntry(t, p, "tasks.json", helper.ID)
	require.True(t, ok)
	require.NotZero(t, s.Owner, "the helper is not released while its hub may be torn down")

	joined, _, err := r.b.CreateWorkspace(prototest.CreateRequest(proto.Workspace{
		Path: p.dir, DataDir: p.dataDir, ClientID: joiner, YOLO: true,
	}))
	require.NoError(t, err)
	require.Same(t, ws, joined)
	r.model.waitHeld(t, "a1", 0)
	r.model.waitHeld(t, "a1-helper", 0)
	requireReleased(t, p, "tasks.json", helper.ID)
	require.Eventually(t, func() bool { return len(promptsOf(ws, a)) == 0 }, 10*time.Second, 10*time.Millisecond)
}

// TestQ2InterruptedHelperResumesOnNextJoin: a helper Q2 interrupted starts
// again when the next app joins and starts its agent, on its child chat,
// with its task ID, owned by that app.
func TestQ2InterruptedHelperResumesOnNextJoin(t *testing.T) {
	r := newLiveRig(t)
	a, other, e := newClientID(t), newClientID(t), newClientID(t)
	p := r.project(t)
	ws := r.open(t, p, a, other)
	c := r.chat(t, ws, "C")
	helper := r.spawnHelper(t, ws, a, c, "a1")

	require.NoError(t, r.b.RetireClient(a))
	r.model.waitHeld(t, "a1-helper", 0)
	requireReleased(t, p, "tasks.json", helper.ID)

	require.Same(t, ws, r.open(t, p, e))
	r.model.waitHeld(t, "a1-helper", 1)
	task, ok := sessionTask(c, helper.Name)
	require.True(t, ok)
	require.Equal(t, helper.ID, task.ID, "the same task ID")
	require.Equal(t, helper.ChildID, task.ChildID, "on its child chat")
	require.Equal(t, agent.TaskRunning, task.Status)
	require.Equal(t, e, task.StartedBy, "owned by the app that joined")
	require.Equal(t, 2, r.model.callsOf("a1-helper"))
}

// TestQ2NoOwnerWorkUnaffected: a turn no app started keeps running when an
// app leaves, even the app that last sent in that chat.
func TestQ2NoOwnerWorkUnaffected(t *testing.T) {
	r := newLiveRig(t)
	a, other := newClientID(t), newClientID(t)
	ws := r.open(t, r.project(t), a, other)
	c, c2 := r.chat(t, ws, "C"), r.chat(t, ws, "C2")
	done := watchRunCompletions(t, ws)

	r.send(t, ws, a, c, "a0", "Say hello.")
	done.wait(t, "a0")
	require.Eventually(t, func() bool { return len(promptsOf(ws, a)) == 0 }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, r.b.SendMessage(ws.ID, "", proto.AgentMessage{SessionID: c, Prompt: "live:hold:n1"}))
	r.model.waitHeld(t, "n1", 1)
	r.hold(t, ws, a, c2, "a1")

	require.NoError(t, r.b.RetireClient(a))
	r.model.waitHeld(t, "a1", 0)
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 1, r.model.heldNow("n1"), "the turn with no owner keeps running")
	require.True(t, ws.coordinator().IsSessionBusy(c))
}

// TestTeardownRecreateResumesOnce: a helper cut off because the last app
// left starts exactly once when the project opens again in the same
// process, on the new hub, with its task ID; it stays saved until it ends.
func TestTeardownRecreateResumesOnce(t *testing.T) {
	r := newLiveRig(t)
	a, n := newClientID(t), newClientID(t)
	p := r.project(t)
	ws := r.open(t, p, a)
	c := r.chat(t, ws, "C")
	helper := r.spawnHelper(t, ws, a, c, "h1")

	require.NoError(t, r.b.RetireClient(a))
	r.model.waitHeld(t, "h1-helper", 0)
	require.Empty(t, agent.SessionTasks(c), "the old hub is no longer listed")
	requireReleased(t, p, "tasks.json", helper.ID)

	ws2 := r.open(t, p, n)
	require.NotEqual(t, ws.ID, ws2.ID)
	require.NoError(t, r.b.InitAgent(context.Background(), ws2.ID, n, true))
	requireResumedOnce(t, r, p, c, helper)

	require.NoError(t, agent.StopSessionTask(c, helper.ID))
	require.Eventually(t, func() bool {
		_, saved := savedEntry(t, p, "tasks.json", helper.ID)
		return !saved
	}, 20*time.Second, 20*time.Millisecond, "an ended helper leaves tasks.json")
}

// requireResumedOnce checks that helper runs again exactly once, on one
// hub, saved as this process's.
func requireResumedOnce(t *testing.T, r *liveRig, p liveProject, chat string, helper agent.Task) {
	t.Helper()
	name := helper.Name
	r.model.waitHeld(t, name, 1)
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 2, r.model.callsOf(name), "the helper starts exactly once more")
	require.Equal(t, 1, r.model.heldNow(name))
	var running []agent.Task
	for _, task := range agent.SessionTasks(chat) {
		if task.ID == helper.ID {
			running = append(running, task)
		}
	}
	require.Len(t, running, 1, "one hub lists it")
	require.Equal(t, agent.TaskRunning, running[0].Status)
	require.Equal(t, helper.ChildID, running[0].ChildID)
	s, ok := savedEntry(t, p, "tasks.json", helper.ID)
	require.True(t, ok, "it stays saved while it runs")
	require.Equal(t, os.Getpid(), s.Owner)
}

// TestRecreateWhileTeardownRuns: the project opens again while the old
// workspace is still shutting down; the helper the old one cut off starts
// exactly once, on the new hub.
func TestRecreateWhileTeardownRuns(t *testing.T) {
	r := newLiveRig(t)
	for round := range 3 {
		a, n := newClientID(t), newClientID(t)
		p := r.project(t)
		ws := r.open(t, p, a)
		c := r.chat(t, ws, "C")
		helper := r.spawnHelper(t, ws, a, c, fmt.Sprintf("r%d", round))

		entered, gate := make(chan struct{}), make(chan struct{})
		SetWorkspaceShutdownFnForTest(ws, func() {
			close(entered)
			<-gate
			ws.Shutdown()
		})
		retired := make(chan error, 1)
		go func() { retired <- r.b.RetireClient(a) }()
		select {
		case <-entered:
		case <-time.After(20 * time.Second):
			t.Fatalf("round %d: teardown did not start", round)
		}

		ws2 := r.open(t, p, n)
		require.NotEqual(t, ws.ID, ws2.ID)
		close(gate)
		require.NoError(t, <-retired)
		require.NoError(t, r.b.InitAgent(context.Background(), ws2.ID, n, true))
		requireResumedOnce(t, r, p, c, helper)

		require.NoError(t, r.b.RetireClient(n))
		r.model.waitHeld(t, helper.Name, 0)
	}
}
