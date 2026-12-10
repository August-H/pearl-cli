package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/August-H/pearl-cli/internal/filelock"
	"github.com/August-H/pearl-cli/internal/pearlpaths"
	"github.com/August-H/pearl-cli/internal/resource"
	"github.com/August-H/pearl-cli/internal/store"
	"github.com/August-H/pearl-cli/internal/workspacepath"
	"github.com/August-H/pearl-cli/openrouter_request"
)

type Server struct {
	store      *store.Store
	manager    *Manager
	autonomous *AutonomousManager
	cancel     context.CancelFunc
	started    time.Time
}

type submitRequest struct {
	Name          string `json:"name"`
	Prompt        string `json:"prompt"`
	WorkspaceRoot string `json:"workspace_root"`
	Folder        string `json:"folder"`
}

type folderRequest struct {
	Name          string `json:"name"`
	WorkspaceRoot string `json:"workspace_root"`
}

type scheduleRequest struct {
	Name            string `json:"name"`
	Prompt          string `json:"prompt"`
	WorkspaceRoot   string `json:"workspace_root"`
	IntervalSeconds int64  `json:"interval_seconds"`
}

type respondRequest struct {
	Response string `json:"response"`
}

type jobActionResponse struct {
	store.Job
	EventSequence int64 `json:"event_sequence"`
}

type jobDetailsResponse struct {
	Job            store.Job             `json:"job"`
	Transcript     []byte                `json:"transcript,omitempty"`
	ToolExecutions []store.ToolExecution `json:"tool_executions"`
	StatusEvents   []store.Event         `json:"status_events,omitempty"`
	// Models lists the models the Free Tier router chose, in first-use order.
	Models     []string             `json:"models,omitempty"`
	ChangeRuns []store.JobChangeRun `json:"change_runs,omitempty"`
}

func Run(ctx context.Context, paths pearlpaths.Paths, runner AgentRunner) error {
	if err := pearlpaths.Ensure(paths); err != nil {
		return fmt.Errorf("create Pearl runtime directory: %w", err)
	}
	// Check first so `pearl daemon run` says so at once when a daemon is up.
	if socketInUse(paths.Socket) {
		return fmt.Errorf("Pearl daemon is already running at %s", paths.Socket)
	}
	release, err := acquireDaemonLock(ctx, filepath.Join(paths.Directory, "daemon.lock"), daemonLockWait)
	if err != nil {
		return err
	}
	// Released last: holding the lock is what makes the socket this daemon's to
	// delete, and it keeps a second daemon away from the database.
	defer release()
	// Earlier versions downloaded their own copy of Codex here. It's about 300 MB
	// and nothing uses it now. Holding the lock means no job is running from it.
	_ = os.RemoveAll(filepath.Join(paths.Directory, "codex"))
	listener, err := listenUnix(paths.Socket)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(paths.Socket)
	}()

	state, err := store.Open(paths.Database)
	if err != nil {
		return fmt.Errorf("open Pearl database: %w", err)
	}
	defer state.Close()
	if err := recoverChanges(ctx, state); err != nil {
		return fmt.Errorf("recover workspace changes: %w", err)
	}
	if _, err := state.RecoverRunningJobs(ctx); err != nil {
		return fmt.Errorf("recover interrupted jobs: %w", err)
	}

	// Missing settings retain stored limits. Malformed settings must not
	// silently disable configured limits.
	if settings, err := openrouter_request.LoadAgentSettings(); err == nil {
		if err := state.SetResourceLimits(ctx, store.ResourceLimits{
			MaxConcurrency: settings.Max_concurrency, MaxSessionJobs: settings.MaxSessionJobs,
			MaxTokens: settings.MaxTokens, MaxCostUSD: settings.MaxCostUSD,
			SessionMaxTokens: settings.SessionMaxTokens, SessionMaxCostUSD: settings.SessionMaxCostUSD,
		}); err != nil {
			return fmt.Errorf("configure resource limits: %w", err)
		}
	} else if !strings.Contains(err.Error(), "settings.json not found") {
		return err
	}
	resources, err := state.ResourceStatus(ctx)
	if err != nil {
		return err
	}
	ctx = resource.WithConcurrency(ctx, resources.Limits.MaxConcurrency)
	runtimeContext, cancel := context.WithCancel(ctx)
	defer cancel()
	manager := NewManager(state, runner)
	manager.Start(runtimeContext)
	autonomous := NewAutonomousManager(
		state, manager, OrchestratorRunner{Ask: askOrchestrator},
	)
	autonomous.Start(runtimeContext)
	server := &Server{
		store: state, manager: manager, autonomous: autonomous,
		cancel: cancel, started: time.Now().UTC(),
	}
	httpServer := &http.Server{
		Handler:           server.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveResult := make(chan error, 1)
	go func() { serveResult <- httpServer.Serve(listener) }()

	var serveErr error
	select {
	case <-runtimeContext.Done():
	case serveErr = <-serveResult:
		cancel()
	}
	shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = httpServer.Shutdown(shutdownContext)
	shutdownCancel()
	manager.Wait()
	autonomous.Wait()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

// daemonLockWait covers a restart, when the old daemon stops answering before it
// has finished stopping its worker.
const daemonLockWait = 15 * time.Second

// acquireDaemonLock makes this process the only daemon for its config folder.
// The operating system drops the lock if the process dies, so it can't go stale.
func acquireDaemonLock(ctx context.Context, path string, wait time.Duration) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	for deadline := time.Now().Add(wait); ; {
		locked, err := filelock.TryLock(file)
		if err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("lock daemon: %w", err)
		}
		if locked {
			return func() {
				filelock.Unlock(file)
				_ = file.Close()
			}, nil
		}
		if time.Now().After(deadline) {
			_ = file.Close()
			return nil, errors.New("another Pearl daemon is running for this config folder")
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// socketInUse reports whether something may be listening on the socket. Only a
// refused connection or a missing file proves nothing is. A slow connection
// means a busy daemon, whose socket must not be replaced.
func socketInUse(socketPath string) bool {
	connection, err := net.DialTimeout("unix", socketPath, 250*time.Millisecond)
	if err == nil {
		_ = connection.Close()
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout() || errors.Is(err, syscall.EAGAIN)
}

func listenUnix(socketPath string) (net.Listener, error) {
	if socketInUse(socketPath) {
		return nil, fmt.Errorf("Pearl daemon is already running at %s", socketPath)
	}
	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace non-socket path %s", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("remove stale Pearl socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen on Pearl socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", s.handleStatus)
	mux.HandleFunc("/v1/jobs", s.handleJobs)
	mux.HandleFunc("/v1/jobs/", s.handleJob)
	mux.HandleFunc("/v1/archive", s.handleArchive)
	mux.HandleFunc("/v1/autonomous", s.handleAutonomous)
	mux.HandleFunc("/v1/autonomous/", s.handleAutonomousSession)
	mux.HandleFunc("/v1/folders", s.handleFolders)
	mux.HandleFunc("/v1/folders/", s.handleFolder)
	mux.HandleFunc("/v1/schedules", s.handleSchedules)
	mux.HandleFunc("/v1/schedules/", s.handleSchedule)
	mux.HandleFunc("/v1/shutdown", s.handleShutdown)
	return mux
}

func (s *Server) handleAutonomous(writer http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodPost:
		var input store.AutonomousConfig
		if err := decodeJSON(request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		if err := validateAutonomousConfig(&input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		workspace, err := validateWorkspace(input.WorkspaceRoot)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		input.WorkspaceRoot = workspace
		session, err := s.store.CreateAutonomousSession(request.Context(), input)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		s.autonomous.Wake()
		writeJSON(writer, http.StatusAccepted, session)
	case http.MethodGet:
		session, err := s.store.LatestAutonomousSession(request.Context())
		if err != nil {
			writeError(writer, http.StatusNotFound, err)
			return
		}
		writeJSON(writer, http.StatusOK, session)
	default:
		methodNotAllowed(writer)
	}
}

func (s *Server) handleAutonomousSession(
	writer http.ResponseWriter,
	request *http.Request,
) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(request.URL.Path, "/v1/autonomous/"), "/"), "/")
	id := parts[0]
	switch {
	case id == "" || len(parts) > 2 || len(parts) == 2 && parts[1] != "cancel":
		http.NotFound(writer, request)
	case len(parts) == 2:
		if request.Method != http.MethodPost {
			methodNotAllowed(writer)
			return
		}
		if err := s.autonomous.Stop(request.Context(), id); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	case request.Method != http.MethodGet:
		methodNotAllowed(writer)
	default:
		details, err := s.store.AutonomousDetails(request.Context(), id)
		if err != nil {
			writeError(writer, http.StatusNotFound, err)
			return
		}
		writeJSON(writer, http.StatusOK, details)
	}
}

func (s *Server) handleArchive(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		methodNotAllowed(writer)
		return
	}
	limit, _ := strconv.Atoi(request.URL.Query().Get("limit"))
	jobs, err := s.store.ListArchivedJobs(request.Context(), limit)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	writeJSON(writer, http.StatusOK, jobs)
}

func (s *Server) handleStatus(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		methodNotAllowed(writer)
		return
	}
	queued, err := s.store.CountJobs(request.Context(), store.JobQueued)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	waitingInput, err := s.store.CountJobs(request.Context(), store.JobWaitingInput)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	resources, err := s.store.ResourceStatus(request.Context())
	if err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"resources":          resources,
		"running":            true,
		"worker_count":       resources.Limits.MaxConcurrency,
		"current_job_id":     s.manager.Current(),
		"queued_jobs":        queued,
		"waiting_input_jobs": waitingInput,
		"started_at":         s.started,
	})
}

func (s *Server) handleJobs(writer http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodPost:
		var input submitRequest
		if err := decodeJSON(request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		input.Prompt = strings.TrimSpace(input.Prompt)
		input.Name = strings.TrimSpace(input.Name)
		if input.Prompt == "" {
			writeError(writer, http.StatusBadRequest, errors.New("prompt cannot be empty"))
			return
		}
		if err := store.ValidateJobName(input.Name); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		var job store.Job
		var err error
		if folderName := strings.TrimSpace(input.Folder); folderName != "" {
			folder, folderErr := s.store.GetFolder(request.Context(), folderName)
			if folderErr != nil {
				writeError(writer, http.StatusBadRequest, folderErr)
				return
			}
			if _, err := validateWorkspace(folder.WorkspaceRoot); err != nil {
				writeError(writer, http.StatusBadRequest, fmt.Errorf("folder %q: %w", folder.Name, err))
				return
			}
			job, err = s.store.CreatePendingFolderJob(
				request.Context(), input.Name, input.Prompt, "", folder.Name,
			)
		} else {
			var workspace string
			workspace, err = validateWorkspace(input.WorkspaceRoot)
			if err != nil {
				writeError(writer, http.StatusBadRequest, err)
				return
			}
			job, err = s.store.CreatePendingJob(
				request.Context(), input.Name, input.Prompt, workspace, "",
			)
		}
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSON(writer, http.StatusAccepted, job)
	case http.MethodGet:
		var jobs []store.Job
		var err error
		if request.URL.Query().Get("active") == "1" {
			jobs, err = s.store.ListActiveJobs(request.Context())
		} else {
			limit, _ := strconv.Atoi(request.URL.Query().Get("limit"))
			offset, _ := strconv.Atoi(request.URL.Query().Get("offset"))
			jobs, err = s.store.ListJobsPage(request.Context(), limit, offset)
		}
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		writeJSON(writer, http.StatusOK, jobs)
	default:
		methodNotAllowed(writer)
	}
}

func (s *Server) handleJob(writer http.ResponseWriter, request *http.Request) {
	path := strings.TrimPrefix(request.URL.Path, "/v1/jobs/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(writer, request)
		return
	}
	jobID := parts[0]
	if len(parts) == 1 {
		switch request.Method {
		case http.MethodGet:
			job, err := s.store.GetJob(request.Context(), jobID)
			if err != nil {
				writeError(writer, http.StatusNotFound, err)
				return
			}
			writeJSON(writer, http.StatusOK, job)
		case http.MethodDelete:
			archivedJob, _ := s.store.GetJob(request.Context(), jobID)
			if err := s.store.ArchiveJob(request.Context(), jobID); err != nil {
				writeError(writer, http.StatusBadRequest, err)
				return
			}
			s.manager.CleanupWorktree(request.Context(), archivedJob)
			writer.WriteHeader(http.StatusNoContent)
		default:
			methodNotAllowed(writer)
		}
		return
	}
	if len(parts) != 2 {
		http.NotFound(writer, request)
		return
	}
	switch parts[1] {
	case "details":
		if request.Method != http.MethodGet {
			methodNotAllowed(writer)
			return
		}
		job, err := s.store.GetJob(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusNotFound, err)
			return
		}
		transcript, err := s.store.LoadTranscript(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		toolExecutions, err := s.store.ListToolExecutions(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		statusEvents, err := s.store.StatusTransitions(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		modelEvents, err := s.store.EventsOfType(request.Context(), jobID, "model")
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		changeRuns, err := s.store.ListChangeRuns(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		var models []string
		seenModels := make(map[string]bool)
		for _, event := range modelEvents {
			if model := strings.TrimSpace(event.Data); model != "" && !seenModels[model] {
				seenModels[model] = true
				models = append(models, model)
			}
		}
		writeJSON(writer, http.StatusOK, jobDetailsResponse{
			Job:            job,
			Transcript:     transcript,
			ToolExecutions: toolExecutions,
			StatusEvents:   statusEvents,
			Models:         models,
			ChangeRuns:     changeRuns,
		})
	case "run":
		if request.Method != http.MethodPost {
			methodNotAllowed(writer)
			return
		}
		job, eventSequence, err := s.store.RunJob(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		s.manager.Wake()
		writeJSON(writer, http.StatusOK, jobActionResponse{
			Job:           job,
			EventSequence: eventSequence,
		})
	case "cancel":
		if request.Method != http.MethodPost {
			methodNotAllowed(writer)
			return
		}
		job, err := s.store.RequestCancel(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		if job.Status == store.JobRunning {
			s.manager.Cancel(jobID)
		} else {
			s.manager.CleanupWorktree(request.Context(), job)
		}
		writeJSON(writer, http.StatusOK, job)
	case "retry":
		if request.Method != http.MethodPost {
			methodNotAllowed(writer)
			return
		}
		job, eventSequence, err := s.store.RetryJob(request.Context(), jobID)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		s.manager.Wake()
		writeJSON(writer, http.StatusOK, jobActionResponse{
			Job:           job,
			EventSequence: eventSequence,
		})
	case "respond":
		if request.Method != http.MethodPost {
			methodNotAllowed(writer)
			return
		}
		var input respondRequest
		if err := decodeJSON(request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		job, eventSequence, err := s.store.RespondToJob(
			request.Context(), jobID, input.Response,
		)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		s.manager.Wake()
		writeJSON(writer, http.StatusOK, jobActionResponse{
			Job:           job,
			EventSequence: eventSequence,
		})
	case "events":
		if request.Method != http.MethodGet {
			methodNotAllowed(writer)
			return
		}
		s.streamEvents(writer, request, jobID)
	default:
		http.NotFound(writer, request)
	}
}

func (s *Server) streamEvents(writer http.ResponseWriter, request *http.Request, jobID string) {
	if _, err := s.store.GetJob(request.Context(), jobID); err != nil {
		writeError(writer, http.StatusNotFound, err)
		return
	}
	flusher, ok := writer.(http.Flusher)
	if !ok {
		writeError(writer, http.StatusInternalServerError, errors.New("streaming is unavailable"))
		return
	}
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.WriteHeader(http.StatusOK)
	flusher.Flush()
	sequence, _ := strconv.ParseInt(request.URL.Query().Get("after"), 10, 64)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	liveMarked := false
	for {
		events, err := s.store.EventsAfter(request.Context(), jobID, sequence, 200)
		if err != nil {
			return
		}
		for _, event := range events {
			payload, _ := json.Marshal(event)
			if _, err := fmt.Fprintf(writer, "data: %s\n\n", payload); err != nil {
				return
			}
			sequence = event.Sequence
		}
		if len(events) > 0 {
			flusher.Flush()
		}
		if !liveMarked && len(events) < 200 {
			liveMarked = true
			if _, err := fmt.Fprint(writer, "data: {\"type\":\"live\"}\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
		job, err := s.store.GetJob(request.Context(), jobID)
		if err != nil || ((job.Terminal() || job.Status == store.JobWaitingInput) && len(events) == 0) {
			return
		}
		select {
		case <-request.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) handleSchedules(writer http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodGet:
		schedules, err := s.store.ListSchedules(request.Context())
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		writeJSON(writer, http.StatusOK, schedules)
	case http.MethodPost:
		var input scheduleRequest
		if err := decodeJSON(request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		workspace, err := validateWorkspace(input.WorkspaceRoot)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		if strings.TrimSpace(input.Prompt) == "" {
			writeError(writer, http.StatusBadRequest, errors.New("prompt cannot be empty"))
			return
		}
		name := strings.TrimSpace(input.Name)
		if name == "" {
			name = "scheduled task"
		}
		if err := store.ValidateScheduleName(name); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		schedule, err := s.store.CreateSchedule(
			request.Context(), name, input.Prompt, workspace,
			time.Duration(input.IntervalSeconds)*time.Second,
		)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSON(writer, http.StatusCreated, schedule)
	default:
		methodNotAllowed(writer)
	}
}

func (s *Server) handleSchedule(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodDelete {
		methodNotAllowed(writer)
		return
	}
	id := strings.Trim(strings.TrimPrefix(request.URL.Path, "/v1/schedules/"), "/")
	if id == "" {
		http.NotFound(writer, request)
		return
	}
	if err := s.store.DeleteSchedule(request.Context(), id); err != nil {
		writeError(writer, http.StatusNotFound, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleFolders(writer http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodGet:
		folders, err := s.store.ListFolders(request.Context())
		if err != nil {
			writeError(writer, http.StatusInternalServerError, err)
			return
		}
		writeJSON(writer, http.StatusOK, folders)
	case http.MethodPost:
		var input folderRequest
		if err := decodeJSON(request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		workspace, err := validateWorkspace(input.WorkspaceRoot)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		folder, err := s.store.CreateFolder(request.Context(), input.Name, workspace)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSON(writer, http.StatusCreated, folder)
	default:
		methodNotAllowed(writer)
	}
}

func (s *Server) handleFolder(writer http.ResponseWriter, request *http.Request) {
	name := strings.Trim(strings.TrimPrefix(request.URL.Path, "/v1/folders/"), "/")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(writer, request)
		return
	}
	switch request.Method {
	case http.MethodPatch:
		var input folderRequest
		if err := decodeJSON(request, &input); err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		workspace, err := validateWorkspace(input.WorkspaceRoot)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		folder, err := s.store.SetFolderWorkspace(request.Context(), name, workspace)
		if err != nil {
			writeError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSON(writer, http.StatusOK, folder)
	case http.MethodDelete:
		if err := s.store.DeleteFolder(request.Context(), name); err != nil {
			writeError(writer, http.StatusNotFound, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	default:
		methodNotAllowed(writer)
	}
}

func (s *Server) handleShutdown(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		methodNotAllowed(writer)
		return
	}
	writeJSON(writer, http.StatusAccepted, map[string]string{"status": "stopping"})
	go s.cancel()
}

func validateWorkspace(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("workspace_root cannot be empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace_root %q is not a directory", absolute)
	}
	if err := workspacepath.CheckJobDirectory(absolute); err != nil {
		return "", err
	}
	// Enforce approved_workspace_roots early so invalid submissions fail
	// fast instead of sitting in the queue and failing when the worker runs.
	settings, err := openrouter_request.LoadAgentSettings()
	if err != nil {
		if strings.Contains(err.Error(), "settings.json not found") {
			return absolute, nil
		}
		return "", err
	}
	if err := openrouter_request.ValidateApprovedWorkspace(
		absolute, settings.Approved_workspace_roots,
	); err != nil {
		return "", err
	}
	return absolute, nil
}

func decodeJSON(request *http.Request, target any) error {
	decoder := json.NewDecoder(io.LimitReader(request.Body, 2<<20))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

func writeError(writer http.ResponseWriter, status int, err error) {
	writeJSON(writer, status, map[string]string{"error": err.Error()})
}

func methodNotAllowed(writer http.ResponseWriter) {
	writeError(writer, http.StatusMethodNotAllowed, errors.New("method not allowed"))
}
