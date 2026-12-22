// Command projectreview-web serves an interactive, local-only review example.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/flowgraph"
	"github.com/apus-run/gala/components/workflows/contrib/gormstore"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed web/*
var assets embed.FS

type board struct {
	client *workflows.Client
	worker *workflows.Worker
	tasks  *humantask.Service
	graph  *flowgraph.Graph
	handle workflows.Handle[reviewResult]
	db     io.Closer
}

func newBoard(ctx context.Context, clock func() time.Time) (*board, error) {
	graph, err := reviewGraph()
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(sqlite.Open("file::memory:?_pragma=foreign_keys(1)"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return nil, err
	}
	conn, err := db.DB()
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	ready := false
	defer func() {
		if !ready {
			_ = conn.Close()
		}
	}()
	persistence, err := gormstore.New(db)
	if err != nil {
		return nil, err
	}
	if err = persistence.Migrate(ctx); err != nil {
		return nil, err
	}
	client, err := workflows.NewClient(persistence, workflows.WithClock(clock))
	if err != nil {
		return nil, err
	}
	tasks, err := humantask.New(db, persistence, client, humantask.WithClock(clock))
	if err != nil {
		return nil, err
	}
	if err = tasks.Migrate(ctx); err != nil {
		return nil, err
	}
	worker, err := client.NewWorker(review.Bind(func(run *workflows.Run, material string) (reviewResult, error) {
		return reviewProject(tasks, run, material)
	}))
	if err != nil {
		return nil, err
	}
	handle, err := client.Start(ctx, review, initialMaterial)
	if err != nil {
		return nil, err
	}
	if _, err = worker.Advance(ctx, handle.ID()); err != nil {
		return nil, err
	}
	ready = true
	return &board{client: client, worker: worker, tasks: tasks, graph: graph, handle: handle, db: conn}, nil
}

type inboxTask struct {
	humantask.Task
	Round int  `json:"round"`
	Vote  bool `json:"vote"`
}

func describeTask(task humantask.Task) inboxTask {
	kind, suffix, _ := strings.Cut(task.TaskKey, "/")
	ordinal, _, _ := strings.Cut(suffix, "/")
	round, _ := strconv.Atoi(ordinal)
	return inboxTask{Task: task, Round: round, Vote: kind == "review"}
}

type submission struct {
	RunID     workflows.RunID `json:"run_id"`
	ActorID   string          `json:"actor_id"`
	TaskID    string          `json:"task_id"`
	RequestID string          `json:"request_id"`
	Action    string          `json:"action"`
	Comment   string          `json:"comment"`
	Material  string          `json:"material"`
}

type apiError struct {
	status  int
	message string
}

func (e apiError) Error() string { return e.message }

func (b *board) submit(ctx context.Context, req submission) error {
	if req.RunID != b.handle.ID() {
		return apiError{http.StatusConflict, "演示已重置，请刷新任务。"}
	}
	actor := humantask.Actor{TenantID: tenant, UserID: req.ActorID}
	task, err := b.tasks.GetTask(ctx, actor, req.TaskID)
	if err != nil {
		return err
	}
	if task.RunID != b.handle.ID() {
		return humantask.ErrNotFound
	}
	var data json.RawMessage
	if describeTask(task).Vote {
		if req.Action != "approve" && req.Action != "revise" {
			return apiError{http.StatusUnprocessableEntity, "请选择同意或需补正。"}
		}
	} else {
		material := strings.TrimSpace(req.Material)
		if req.Action != "resubmit" || material == "" || len(material) > 100 || material == task.SubjectRef {
			return apiError{http.StatusUnprocessableEntity, "请输入与原成果不同的材料版本。"}
		}
		// A settled task must reach Submit so an identical retry returns its
		// original receipt instead of being rejected as an old material.
		if task.Status == humantask.Open {
			used, err := b.materialWasSubmitted(ctx, material)
			if err != nil {
				return err
			}
			if used {
				return apiError{http.StatusUnprocessableEntity, "这个材料版本已经提交过，请使用新的版本。"}
			}
		}
		// The value is a string and always has a JSON encoding.
		data, _ = json.Marshal(material)
	}
	comment := strings.TrimSpace(req.Comment)
	if len(comment) > 1500 {
		return apiError{http.StatusUnprocessableEntity, "办理意见过长。"}
	}
	_, err = b.tasks.Submit(ctx, actor, humantask.SubmitRequest{
		TaskID: req.TaskID, RequestID: req.RequestID, Action: req.Action, Comment: comment, Data: data,
	})
	if err != nil {
		return err
	}
	// Submit commits the decision and the signal. Advance consumes the signal
	// synchronously so the next state read sees the result of this interaction.
	if err := b.advanceAfterCommit(ctx); err != nil {
		return apiError{http.StatusServiceUnavailable, "办理已保存，暂未推进流程。可刷新后继续推进。"}
	}
	return nil
}

func (b *board) materialWasSubmitted(ctx context.Context, material string) (bool, error) {
	if material == initialMaterial {
		return true, nil
	}
	encoded, _ := json.Marshal(material)
	var after humantask.Cursor
	for {
		page, err := b.tasks.ListDecisions(ctx, tenant, b.handle.ID(), humantask.PageRequest{After: after})
		if err != nil {
			return false, err
		}
		for _, decision := range page.Decisions {
			if decision.Action == "resubmit" && string(decision.Data) == string(encoded) {
				return true, nil
			}
		}
		if page.Next == nil {
			return false, nil
		}
		after = *page.Next
	}
}

func (b *board) advanceAfterCommit(ctx context.Context) error {
	// A caller can disconnect immediately after the decision commits.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result, err := b.worker.Advance(ctx, b.handle.ID())
	if err != nil {
		return err
	}
	switch result.State {
	case workflows.AdvanceApplied, workflows.AdvanceNotDue, workflows.AdvanceEnded:
		return nil
	default:
		return fmt.Errorf("workflow advance state %d", result.State)
	}
}

type actorView struct {
	person
	Pending int `json:"pending"`
}

type historyItem struct {
	humantask.Decision
	Round    int    `json:"round"`
	Material string `json:"material"`
}

type stateView struct {
	RunID      workflows.RunID      `json:"run_id"`
	Status     workflows.Status     `json:"status"`
	Phase      string               `json:"phase"`
	Round      int                  `json:"round"`
	Material   string               `json:"material"`
	People     []actorView          `json:"people"`
	Tasks      []inboxTask          `json:"tasks"`
	History    []historyItem        `json:"history"`
	Diagram    flowgraph.Definition `json:"diagram"`
	Activity   []flowgraph.Activity `json:"activity"`
	Result     *reviewResult        `json:"result,omitempty"`
	Unconsumed int                  `json:"unconsumed"`
}

func (b *board) snapshot(ctx context.Context, actorID string) (stateView, error) {
	id := b.handle.ID()
	run, found, err := b.client.Find(ctx, id)
	if err != nil {
		return stateView{}, err
	}
	if !found {
		return stateView{}, humantask.ErrNotFound
	}
	view := stateView{
		RunID: id, Status: run.Status, Round: 1, Material: initialMaterial,
		Phase: "review", Diagram: b.graph.Definition(),
		Tasks: []inboxTask{}, History: []historyItem{}, Activity: []flowgraph.Activity{},
	}
	if raw := run.Attributes[positionAttribute]; raw != "" {
		var position reviewPosition
		if err := json.Unmarshal([]byte(raw), &position); err != nil {
			return stateView{}, err
		}
		view.Round, view.Phase, view.Material = position.Round, position.Phase, position.Material
	}
	for _, identity := range people {
		page, err := b.tasks.ListOpen(ctx, humantask.Actor{TenantID: tenant, UserID: identity.ID}, humantask.PageRequest{})
		if err != nil {
			return stateView{}, err
		}
		view.People = append(view.People, actorView{person: identity, Pending: len(page.Tasks)})
		for _, task := range page.Tasks {
			active := describeTask(task)
			if identity.ID == actorID {
				view.Tasks = append(view.Tasks, active)
			}
		}
	}
	for after := uint64(0); ; {
		page, err := b.client.Journal(ctx, id, workflows.PageRequest{After: after, Limit: 64})
		if err != nil {
			return stateView{}, err
		}
		projected, err := b.graph.Project(run, page)
		if err != nil {
			return stateView{}, err
		}
		view.Activity = append(view.Activity, projected.Activity...)
		if page.NextAfter == 0 {
			break
		}
		after = page.NextAfter
	}

	// The demo only exposes its own run. Join each decision with the task
	// that records its round and material reference.
	for after := (humantask.Cursor{}); ; {
		page, err := b.tasks.ListDecisions(ctx, tenant, id, humantask.PageRequest{After: after})
		if err != nil {
			return stateView{}, err
		}
		for _, decision := range page.Decisions {
			task, err := b.tasks.GetTask(ctx, humantask.Actor{TenantID: tenant, UserID: decision.ActorID}, decision.TaskID)
			if err != nil {
				return stateView{}, err
			}
			entry := historyItem{Decision: decision, Round: describeTask(task).Round, Material: task.SubjectRef}
			if decision.Action == "resubmit" {
				if err := json.Unmarshal(decision.Data, &entry.Material); err != nil {
					return stateView{}, err
				}
			}
			view.History = append(view.History, entry)
		}
		if page.Next == nil {
			break
		}
		after = *page.Next
	}
	if !run.Status.Ended() {
		consumed := 0
		for _, entry := range view.Activity {
			if entry.Status == store.EntryComplete && (entry.NodeID == "panel" || entry.NodeID == "revision") {
				consumed++
			}
		}
		view.Unconsumed = max(0, len(view.History)-consumed)
	}
	if run.Status == workflows.StatusCompleted {
		result, err := b.handle.Result(ctx)
		if err != nil {
			return stateView{}, err
		}
		view.Phase, view.Round, view.Material, view.Result = "completed", result.Round, result.Material, &result
	}
	if run.Status == workflows.StatusFailed || run.Status == workflows.StatusCancelled {
		view.Phase = string(run.Status)
	}
	return view, nil
}

type demoServer struct {
	mu      sync.Mutex
	current *board
}

func (d *demoServer) handler() http.Handler {
	web, err := fs.Sub(assets, "web")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web))
	mux.HandleFunc("GET /api/state", d.state)
	mux.HandleFunc("POST /api/decisions", d.decide)
	mux.HandleFunc("POST /api/reset", d.reset)
	mux.HandleFunc("POST /api/advance", d.advance)
	return http.NewCrossOriginProtection().Handler(mux)
}

func knownActor(id string) bool {
	for _, p := range people {
		if p.ID == id {
			return true
		}
	}
	return false
}

func (d *demoServer) state(w http.ResponseWriter, r *http.Request) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = experts[0].ID
	}
	if !knownActor(actor) {
		writeError(w, apiError{http.StatusBadRequest, "请选择演示中的办理身份。"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	view, err := d.current.snapshot(r.Context(), actor)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (d *demoServer) decide(w http.ResponseWriter, r *http.Request) {
	var req submission
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF || !knownActor(req.ActorID) {
		writeError(w, apiError{http.StatusBadRequest, "办理请求无效。"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.current.submit(r.Context(), req); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *demoServer) advance(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunID workflows.RunID `json:"run_id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, apiError{http.StatusBadRequest, "推进请求无效。"})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if req.RunID != d.current.handle.ID() {
		writeError(w, apiError{http.StatusConflict, "演示已重置，请刷新任务。"})
		return
	}
	if err := d.current.advanceAfterCommit(r.Context()); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *demoServer) reset(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	next, err := newBoard(r.Context(), time.Now)
	if err != nil {
		writeError(w, err)
		return
	}
	_ = d.current.db.Close()
	d.current = next
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, err error) {
	var public apiError
	if !errors.As(err, &public) {
		switch {
		case errors.Is(err, humantask.ErrNotFound):
			public = apiError{http.StatusNotFound, "未找到这条任务。"}
		case errors.Is(err, humantask.ErrForbidden):
			public = apiError{http.StatusForbidden, "当前身份无法办理此任务。"}
		case errors.Is(err, humantask.ErrInvalid):
			public = apiError{http.StatusBadRequest, "办理请求无效。"}
		case errors.Is(err, humantask.ErrConflict), errors.Is(err, humantask.ErrClosed), errors.Is(err, humantask.ErrExpired), errors.Is(err, humantask.ErrNotReady):
			public = apiError{http.StatusConflict, "任务已处理、已关闭或暂不可办，请刷新待办。"}
		default:
			log.Printf("projectreview: %v", err)
			public = apiError{http.StatusInternalServerError, "暂时无法读取或更新流程。"}
		}
	}
	writeJSON(w, public.status, map[string]string{"error": public.message})
}

func main() {
	port := flag.Int("port", 8080, "local HTTP port (0 chooses an available port)")
	flag.Parse()
	b, err := newBoard(context.Background(), time.Now)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	d := &demoServer{current: b}
	log.Printf("科研项目复评 http://%s", listener.Addr())
	server := &http.Server{Handler: d.handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.Serve(listener))
}
