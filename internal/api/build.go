package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/builder"
	"github.com/launchit/launchit/internal/store"
)

func (s *Server) imageTag(project, app, buildID string) string {
	tag := fmt.Sprintf("lit/%s-%s:%s", project, app, strings.TrimPrefix(buildID, "bld_")[:10])
	if s.Registry != "" {
		tag = strings.TrimRight(s.Registry, "/") + "/" + tag
	}
	return tag
}

// runBuild builds an image from a tar context, records the build, and on
// success makes it a new release.
func (s *Server) runBuild(ctx context.Context, p *store.Project, a *store.App, source, dockerfile string, tarCtx io.Reader, out io.Writer) (*store.Build, *store.Release, error) {
	if s.Docker == nil {
		return nil, nil, fmt.Errorf("this control plane has no Docker engine for builds")
	}
	b := &store.Build{AppID: a.ID, Source: source}
	if err := s.Store.CreateBuild(ctx, b); err != nil {
		return nil, nil, err
	}
	log := builder.NewBuffer(out)
	tag := s.imageTag(p.Name, a.Name, b.ID)
	s.Bus.Emit(ctx, "build.started", p.ID, a.Name, fmt.Sprintf("building %s from %s", a.Name, source), map[string]any{"build_id": b.ID})
	fmt.Fprintf(log, "==> building %s (build %s)\n", tag, b.ID)
	// Contexts arrive gzipped from the CLI; hand dockerd a plain tar.
	br := bufio.NewReader(tarCtx)
	var buildCtx io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return b, nil, err
		}
		buildCtx = gz
	}
	err := s.Docker.ImageBuild(ctx, buildCtx, tag, dockerfile, nil, log)
	if err == nil && s.Registry != "" {
		fmt.Fprintf(log, "==> pushing %s\n", tag)
		err = s.Docker.ImagePush(ctx, tag, log)
	}
	if err != nil {
		fmt.Fprintf(log, "==> build failed: %v\n", err)
		s.Store.FinishBuild(context.WithoutCancel(ctx), b.ID, "failed", "", log.String())
		s.Bus.Emit(context.WithoutCancel(ctx), "build.failed", p.ID, a.Name, fmt.Sprintf("build %s of %s failed: %v", b.ID, a.Name, err), map[string]any{"build_id": b.ID})
		b.Status = "failed"
		return b, nil, err
	}
	a.Image = tag
	if err := s.Store.UpdateApp(ctx, a); err != nil {
		return b, nil, err
	}
	rel, err := s.Store.NewRelease(ctx, a, "build "+b.ID+" ("+source+")")
	if err != nil {
		return b, nil, err
	}
	fmt.Fprintf(log, "==> released %s v%d — rolling out\n", a.Name, rel.Version)
	s.Store.FinishBuild(ctx, b.ID, "succeeded", tag, log.String())
	s.Bus.Emit(ctx, "build.succeeded", p.ID, a.Name, fmt.Sprintf("build %s of %s succeeded", b.ID, a.Name), map[string]any{"build_id": b.ID, "image": tag})
	s.Bus.Emit(ctx, "deploy.started", p.ID, a.Name, fmt.Sprintf("deploying %s v%d (%s)", a.Name, rel.Version, tag), map[string]any{"release": rel.Version})
	s.kick()
	b.Status, b.Image = "succeeded", tag
	return b, rel, nil
}

// flushWriter flushes after every write so build output streams live.
type flushWriter struct {
	w http.ResponseWriter
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// uploadBuild accepts a (gzipped) tar build context from `launchit deploy`
// and streams the build log back.
func (s *Server) uploadBuild(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	if s.Docker == nil {
		errJSON(w, 501, "builds are not available: the control plane has no Docker engine")
		return
	}
	// We stream the build log while still reading the uploaded context.
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
		s.Log.Warn("full-duplex unavailable; build log will be buffered", "err", err)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(200)
	source := r.URL.Query().Get("source")
	if source == "" {
		source = "upload"
	}
	_, _, err := s.runBuild(r.Context(), p, a, source, r.URL.Query().Get("dockerfile"), http.MaxBytesReader(w, r.Body, 2<<30), flushWriter{w})
	if err != nil {
		fmt.Fprintf(flushWriter{w}, "ERROR: %v\n", err)
	}
}

func (s *Server) listBuilds(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	bs, err := s.Store.ListBuilds(r.Context(), a.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if bs == nil {
		bs = []store.Build{}
	}
	writeJSON(w, 200, bs)
}

func (s *Server) getBuild(w http.ResponseWriter, r *http.Request, u *store.User) {
	_, a := s.app(w, r, u, "viewer")
	if a == nil {
		return
	}
	b, err := s.Store.GetBuild(r.Context(), r.PathValue("build"))
	if err != nil || b.AppID != a.ID {
		errJSON(w, 404, "not found")
		return
	}
	writeJSON(w, 200, b)
}

// buildFromGit clones and builds in the background.
func (s *Server) buildFromGit(p *store.Project, a *store.App, repo, branch string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	log := builder.NewBuffer(nil)
	dir, err := builder.GitClone(ctx, repo, branch, log)
	if err != nil {
		b := &store.Build{AppID: a.ID, Source: fmt.Sprintf("git %s@%s", repo, branch)}
		if s.Store.CreateBuild(ctx, b) == nil {
			s.Store.FinishBuild(ctx, b.ID, "failed", "", log.String()+"\n"+err.Error())
		}
		s.Bus.Emit(ctx, "build.failed", p.ID, a.Name, fmt.Sprintf("git clone for %s failed: %v", a.Name, err), nil)
		return
	}
	defer os.RemoveAll(dir)
	if !builder.HasDockerfile(dir, "") {
		s.Bus.Emit(ctx, "build.failed", p.ID, a.Name, fmt.Sprintf("%s@%s has no Dockerfile at the repository root", repo, branch), nil)
		return
	}
	source := fmt.Sprintf("git %s@%s %s", repo, branch, builder.GitHead(dir))
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(builder.TarDir(dir, pw)) }()
	if _, _, err := s.runBuild(ctx, p, a, source, "", pr, nil); err != nil {
		s.Log.Warn("git build failed", "app", a.Name, "err", err)
	}
}

func (s *Server) gitDeploy(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, a := s.app(w, r, u, "member")
	if a == nil {
		return
	}
	var in struct {
		Repo     string `json:"repo"`
		Branch   string `json:"branch"`
		Previews *bool  `json:"previews"`
	}
	if err := decode(r, &in); err != nil {
		errJSON(w, 400, "%v", err)
		return
	}
	if in.Repo != "" {
		a.GitRepo = in.Repo
	}
	if in.Branch != "" {
		a.GitBranch = in.Branch
	}
	if a.GitBranch == "" {
		a.GitBranch = "main"
	}
	if in.Previews != nil {
		a.Previews = *in.Previews
	}
	if a.GitRepo == "" {
		errJSON(w, 400, "repo is required")
		return
	}
	if err := s.Store.UpdateApp(r.Context(), a); err != nil {
		s.storeErr(w, err)
		return
	}
	go s.buildFromGit(p, a, a.GitRepo, a.GitBranch)
	writeJSON(w, 202, map[string]any{
		"status":         "building",
		"repo":           a.GitRepo,
		"branch":         a.GitBranch,
		"webhook_url":    "/v1/hooks/git/" + a.ID,
		"webhook_secret": a.WebhookSecret,
	})
}

// gitWebhook handles push events from GitHub, Gitea or GitLab. Pushes to
// the app's branch deploy the app; pushes to other branches create or
// update preview environments (when enabled); branch deletion tears the
// preview down.
func (s *Server) gitWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := s.Store.GetAppByID(ctx, r.PathValue("appID"))
	if err != nil {
		errJSON(w, 404, "not found")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		errJSON(w, 400, "read body")
		return
	}
	ok := builder.VerifyGitHubSignature(a.WebhookSecret, body, r.Header.Get("X-Hub-Signature-256")) ||
		(a.WebhookSecret != "" && (r.Header.Get("X-Gitlab-Token") == a.WebhookSecret || r.URL.Query().Get("secret") == a.WebhookSecret))
	if !ok {
		errJSON(w, 401, "bad signature")
		return
	}
	if ev := r.Header.Get("X-GitHub-Event"); ev == "ping" {
		writeJSON(w, 200, map[string]string{"ok": "pong"})
		return
	}
	var push struct {
		Ref        string `json:"ref"`
		Deleted    bool   `json:"deleted"`
		After      string `json:"after"`
		Repository struct {
			CloneURL   string `json:"clone_url"`
			GitHTTPURL string `json:"git_http_url"` // gitlab
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &push); err != nil || !strings.HasPrefix(push.Ref, "refs/heads/") {
		writeJSON(w, 202, map[string]string{"ignored": "not a branch push"})
		return
	}
	branch := strings.TrimPrefix(push.Ref, "refs/heads/")
	if strings.Trim(push.After, "0") == "" && push.After != "" {
		push.Deleted = true
	}
	repo := a.GitRepo
	if repo == "" {
		repo = push.Repository.CloneURL
		if repo == "" {
			repo = push.Repository.GitHTTPURL
		}
	}
	main := a.GitBranch
	if main == "" {
		main = "main"
	}
	p, err := s.Store.ProjectByID(ctx, a.ProjectID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if branch == main {
		if push.Deleted {
			writeJSON(w, 202, map[string]string{"ignored": "main branch deleted"})
			return
		}
		go s.buildFromGit(p, a, repo, branch)
		writeJSON(w, 202, map[string]string{"deploying": a.Name, "branch": branch})
		return
	}
	if !a.Previews || a.ParentAppID != nil {
		writeJSON(w, 202, map[string]string{"ignored": "previews disabled for this app"})
		return
	}
	slug := builder.Slug(branch)
	name := a.Name + "-" + slug
	if len(name) > 40 {
		name = strings.Trim(name[:40], "-")
	}
	pv, err := s.Store.GetApp(ctx, p.ID, name)
	if push.Deleted {
		if err == nil {
			go s.removeApp(context.WithoutCancel(ctx), p, pv)
		}
		writeJSON(w, 202, map[string]string{"removing_preview": name})
		return
	}
	if err != nil {
		pv = &store.App{ProjectID: p.ID, Project: p.Name, Name: name, Replicas: 1, Strategy: "rolling", ParentAppID: &a.ID, GitRepo: repo, GitBranch: branch}
		pv.AppSpec = a.AppSpec
		pv.Env = map[string]string{"LAUNCHIT_PREVIEW": "true", "LAUNCHIT_PREVIEW_BRANCH": branch}
		for k, v := range a.Env {
			pv.Env[k] = v
		}
		pv.Volumes = nil // previews never touch production data
		pv.Domains = nil
		for _, d := range a.Domains {
			pv.Domains = append(pv.Domains, slug+"."+d)
		}
		if err := s.checkQuota(ctx, p, "", true, 1, pv.MemoryMB); err != nil {
			errJSON(w, 403, "%v", err)
			return
		}
		if err := s.Store.CreateApp(ctx, pv); err != nil {
			s.storeErr(w, err)
			return
		}
		s.Bus.Emit(ctx, "preview.created", p.ID, name, fmt.Sprintf("preview environment %s created for branch %s", name, branch), map[string]any{"domains": pv.Domains})
	}
	go s.buildFromGit(p, pv, repo, branch)
	writeJSON(w, 202, map[string]any{"preview": name, "branch": branch, "domains": pv.Domains})
}

// removeApp scales an app to zero, waits for its containers to go, and
// deletes it.
func (s *Server) removeApp(ctx context.Context, p *store.Project, a *store.App) {
	s.Store.SetReplicas(ctx, a.ID, 0)
	s.kick()
	for i := 0; i < 60; i++ {
		cs, _ := s.Store.ListContainers(ctx, store.ContainerFilter{AppID: a.ID})
		if len(cs) == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	s.Store.DeleteApp(ctx, a.ID)
	s.Bus.Emit(ctx, "app.deleted", p.ID, a.Name, fmt.Sprintf("app %s/%s deleted", p.Name, a.Name), nil)
}
