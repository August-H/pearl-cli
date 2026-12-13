package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/internal/pearlpaths"
	"github.com/August-H/pearl-cli/internal/store"
)

type daemonClient struct {
	http      *http.Client
	mu        sync.Mutex
	snapshots [4]daemonSnapshot
}

const maxSnapshotBytes = 2 << 20

type daemonSnapshot struct {
	path string
	tag  string
	body []byte
}

func (c *daemonClient) snapshot(path string) daemonSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, snapshot := range c.snapshots {
		if snapshot.path == path {
			return snapshot
		}
	}
	return daemonSnapshot{}
}

func (c *daemonClient) remember(snapshot daemonSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for index, previous := range c.snapshots {
		if previous.path == snapshot.path {
			c.snapshots[index] = snapshot
			return
		}
	}
	copy(c.snapshots[1:], c.snapshots[:])
	c.snapshots[0] = snapshot
}

type jobDetails struct {
	Job            store.Job             `json:"job"`
	Transcript     []byte                `json:"transcript,omitempty"`
	ToolExecutions []store.ToolExecution `json:"tool_executions"`
	StatusEvents   []store.Event         `json:"status_events"`
	Models         []string              `json:"models"`
	ChangeRuns     []store.JobChangeRun  `json:"change_runs,omitempty"`
}

type jobViewResponse struct {
	jobDetails
	sections []jobViewSection
}

func (view *jobViewResponse) readStream(response *http.Response) error {
	_, params, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	stream := multipart.NewReader(response.Body, params["boundary"])
	metadata, err := stream.NextPart()
	if err != nil {
		return err
	}
	if err := json.NewDecoder(metadata).Decode(&view.jobDetails); err != nil {
		return err
	}
	transcript, err := stream.NextPart()
	if err != nil {
		return err
	}
	view.sections, err = buildJobViewSectionsFrom(view.jobDetails, transcript)
	if err != nil {
		return err
	}
	if _, err := stream.NextPart(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected part after job transcript")
		}
		return err
	}
	return nil
}

func newDaemonClient() (*daemonClient, error) {
	paths, err := pearlpaths.Resolve()
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", paths.Socket)
		},
	}
	return &daemonClient{http: &http.Client{Transport: transport}}, nil
}

func (c *daemonClient) request(
	ctx context.Context,
	method, path string,
	input, output any,
) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://pearl"+path, body)
	if err != nil {
		return err
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	var previous daemonSnapshot
	if method == http.MethodGet && output != nil {
		previous = c.snapshot(path)
		if previous.tag != "" {
			request.Header.Set("If-None-Match", previous.tag)
		}
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("Pearl daemon is unavailable: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified && previous.tag != "" {
		return json.Unmarshal(previous.body, output)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var daemonError struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&daemonError); err == nil && daemonError.Error != "" {
			return errors.New(daemonError.Error)
		}
		return fmt.Errorf("Pearl daemon returned %s", response.Status)
	}
	if output == nil || response.StatusCode == http.StatusNoContent {
		return nil
	}
	if view, ok := output.(*jobViewResponse); ok && strings.HasPrefix(response.Header.Get("Content-Type"), "multipart/mixed;") {
		return view.readStream(response)
	}
	if tag := response.Header.Get("ETag"); method == http.MethodGet && tag != "" {
		data, err := io.ReadAll(io.LimitReader(response.Body, maxSnapshotBytes+1))
		if err != nil {
			return err
		}
		if len(data) > maxSnapshotBytes {
			return json.NewDecoder(io.MultiReader(bytes.NewReader(data), response.Body)).Decode(output)
		}
		if err := json.Unmarshal(data, output); err != nil {
			return err
		}
		c.remember(daemonSnapshot{path: path, tag: tag, body: data})
		return nil
	}
	return json.NewDecoder(response.Body).Decode(output)
}

func (c *daemonClient) submit(ctx context.Context, prompt, workspace string) (store.Job, error) {
	return c.submitNamed(ctx, "", prompt, workspace)
}

func (c *daemonClient) submitNamed(
	ctx context.Context,
	name, prompt, workspace string,
) (store.Job, error) {
	return c.submitJob(ctx, name, prompt, workspace, "")
}

// submitJob creates a pending job. A folder supplies the directory, so
// workspace is ignored when folder is set.
func (c *daemonClient) submitJob(
	ctx context.Context,
	name, prompt, workspace, folder string,
) (store.Job, error) {
	var job store.Job
	input := map[string]string{"prompt": prompt}
	if folder = strings.TrimSpace(folder); folder != "" {
		input["folder"] = folder
	} else {
		input["workspace_root"] = workspace
	}
	if name = strings.TrimSpace(name); name != "" {
		input["name"] = name
	}
	err := c.request(ctx, http.MethodPost, "/v1/jobs", input, &job)
	return job, err
}

func (c *daemonClient) folders(ctx context.Context) ([]store.Folder, error) {
	var folders []store.Folder
	err := c.request(ctx, http.MethodGet, "/v1/folders", nil, &folders)
	return folders, err
}

func (c *daemonClient) createFolder(ctx context.Context, name, workspace string) (store.Folder, error) {
	var folder store.Folder
	err := c.request(ctx, http.MethodPost, "/v1/folders", map[string]string{
		"name": name, "workspace_root": workspace,
	}, &folder)
	return folder, err
}

func (c *daemonClient) setFolderWorkspace(
	ctx context.Context,
	name, workspace string,
) (store.Folder, error) {
	var folder store.Folder
	err := c.request(ctx, http.MethodPatch, "/v1/folders/"+url.PathEscape(name),
		map[string]string{"workspace_root": workspace}, &folder)
	return folder, err
}

func (c *daemonClient) deleteFolder(ctx context.Context, name string) error {
	return c.request(ctx, http.MethodDelete, "/v1/folders/"+url.PathEscape(name), nil, nil)
}

func (c *daemonClient) jobs(ctx context.Context) ([]store.Job, error) {
	return c.listJobs(ctx, true)
}

func (c *daemonClient) listJobs(ctx context.Context, summary bool) ([]store.Job, error) {
	const pageSize = 500
	var jobs []store.Job
	for offset := 0; ; offset += pageSize {
		var page []store.Job
		path := "/v1/jobs?limit=" + strconv.Itoa(pageSize) +
			"&offset=" + strconv.Itoa(offset)
		if summary {
			path += "&view=summary"
		}
		if err := c.request(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		if offset > 0 && len(page) > 0 && len(jobs) > 0 && page[0].ID == jobs[0].ID {
			return nil, errors.New(
				"running Pearl daemon does not support paginated job lists; run `pearl daemon restart`",
			)
		}
		if offset == 0 {
			jobs = page
		} else {
			jobs = append(jobs, page...)
		}
		if len(page) < pageSize {
			return jobs, nil
		}
	}
}

func (c *daemonClient) archivedJobs(ctx context.Context) ([]store.Job, error) {
	return c.listArchivedJobs(ctx, true)
}

func (c *daemonClient) listArchivedJobs(ctx context.Context, summary bool) ([]store.Job, error) {
	var jobs []store.Job
	path := "/v1/archive"
	if summary {
		path += "?view=summary"
	}
	err := c.request(ctx, http.MethodGet, path, nil, &jobs)
	return jobs, err
}

func (c *daemonClient) createAutonomousSession(
	ctx context.Context,
	config store.AutonomousConfig,
) (store.AutonomousSession, error) {
	var session store.AutonomousSession
	err := c.request(ctx, http.MethodPost, "/v1/autonomous", config, &session)
	return session, err
}

func (c *daemonClient) stopAutonomousSession(ctx context.Context, id string) error {
	return c.request(ctx, http.MethodPost, "/v1/autonomous/"+url.PathEscape(id)+"/cancel", nil, nil)
}

func (c *daemonClient) latestAutonomousSession(
	ctx context.Context,
) (store.AutonomousSession, error) {
	var session store.AutonomousSession
	err := c.request(ctx, http.MethodGet, "/v1/autonomous", nil, &session)
	return session, err
}

func (c *daemonClient) autonomousDetails(
	ctx context.Context,
	id string,
) (store.AutonomousDetails, error) {
	var details store.AutonomousDetails
	err := c.request(
		ctx, http.MethodGet, "/v1/autonomous/"+url.PathEscape(id), nil, &details,
	)
	return details, err
}

func (c *daemonClient) job(ctx context.Context, id string) (store.Job, error) {
	var job store.Job
	err := c.request(ctx, http.MethodGet, "/v1/jobs/"+url.PathEscape(id), nil, &job)
	return job, err
}

func (c *daemonClient) archiveJob(ctx context.Context, id string) error {
	return c.request(
		ctx, http.MethodDelete, "/v1/jobs/"+url.PathEscape(id), nil, nil,
	)
}

func (c *daemonClient) jobDetails(ctx context.Context, id string) (jobDetails, error) {
	var details jobDetails
	err := c.request(
		ctx,
		http.MethodGet,
		"/v1/jobs/"+url.PathEscape(id)+"/details",
		nil,
		&details,
	)
	return details, err
}

func (c *daemonClient) jobView(ctx context.Context, id string) (jobDetails, []jobViewSection, error) {
	var view jobViewResponse
	path := "/v1/jobs/" + url.PathEscape(id) + "/details?view=stream"
	err := c.request(ctx, http.MethodGet, path, nil, &view)
	if err == nil && view.sections == nil {
		view.sections, err = buildJobViewSections(view.jobDetails)
	}
	return view.jobDetails, view.sections, err
}

func (c *daemonClient) jobAction(ctx context.Context, id, action string) (store.Job, error) {
	var job store.Job
	err := c.request(ctx, http.MethodPost,
		"/v1/jobs/"+url.PathEscape(id)+"/"+action, map[string]string{}, &job)
	return job, err
}

func (c *daemonClient) retryJob(ctx context.Context, id string) (store.Job, int64, error) {
	var response struct {
		store.Job
		EventSequence int64 `json:"event_sequence"`
	}
	err := c.request(ctx, http.MethodPost,
		"/v1/jobs/"+url.PathEscape(id)+"/retry", map[string]string{}, &response)
	return response.Job, response.EventSequence, err
}

func (c *daemonClient) startJob(ctx context.Context, id string) (store.Job, int64, error) {
	var response struct {
		store.Job
		EventSequence int64 `json:"event_sequence"`
	}
	err := c.request(ctx, http.MethodPost,
		"/v1/jobs/"+url.PathEscape(id)+"/run", map[string]string{}, &response)
	return response.Job, response.EventSequence, err
}

func (c *daemonClient) respondToJob(
	ctx context.Context,
	id, responseText string,
) (store.Job, int64, error) {
	var response struct {
		store.Job
		EventSequence int64 `json:"event_sequence"`
	}
	err := c.request(ctx, http.MethodPost,
		"/v1/jobs/"+url.PathEscape(id)+"/respond",
		map[string]string{"response": responseText}, &response)
	return response.Job, response.EventSequence, err
}

func (c *daemonClient) status(ctx context.Context) (map[string]any, error) {
	var status map[string]any
	err := c.request(ctx, http.MethodGet, "/v1/status", nil, &status)
	return status, err
}

func (c *daemonClient) shutdown(ctx context.Context) error {
	return c.request(ctx, http.MethodPost, "/v1/shutdown", map[string]string{}, nil)
}

func (c *daemonClient) streamEvents(
	ctx context.Context,
	jobID string,
	after int64,
	consume func(store.Event) error,
) error {
	endpoint := "http://pearl/v1/jobs/" + url.PathEscape(jobID) +
		"/events?after=" + strconv.FormatInt(after, 10)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("Pearl daemon is unavailable: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Pearl daemon returned %s", response.Status)
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		var event store.Event
		if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &event); err != nil {
			return err
		}
		if err := consume(event); err != nil {
			return err
		}
	}
	return scanner.Err()
}
