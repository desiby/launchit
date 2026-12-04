package agent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/docker"
)

// handler is the agent's local API, called by the control plane only.
func (a *Agent) handler() http.Handler {
	m := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(tok), []byte(a.cfg.JoinToken)) != 1 {
				http.Error(w, "unauthorized", 401)
				return
			}
			h(w, r)
		}
	}
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		mesh, netp := a.meshMsg, a.netMsg
		a.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "node": a.cfg.Name, "node_id": a.reg.NodeID, "mesh": mesh, "dns": a.dns != nil, "network_policy": netp})
	})
	m.HandleFunc("GET /logs", auth(a.logs))
	m.HandleFunc("POST /snapshot", auth(a.snapshot))
	m.HandleFunc("POST /restore", auth(a.restore))
	m.HandleFunc("DELETE /volume", auth(a.deleteVolume))
	return m
}

// ownContainer verifies a docker id belongs to this node's launchit set.
func (a *Agent) ownContainer(ctx context.Context, id string) bool {
	ci, err := a.dk.ContainerInspect(ctx, id)
	return err == nil && ci.Config.Labels["launchit.node"] == a.cfg.Name
}

func (a *Agent) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("docker_id")
	if !a.ownContainer(r.Context(), id) {
		http.Error(w, "unknown container", 404)
		return
	}
	rc, err := a.dk.ContainerLogs(r.Context(), id, docker.LogOptions{Tail: q.Get("tail"), Follow: q.Get("follow") == "true", Timestamps: q.Get("timestamps") == "true"})
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := rc.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			if fl != nil {
				fl.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

type snapshotOp struct {
	SnapshotID   string `json:"snapshot_id"`
	DockerVolume string `json:"docker_volume"`
	Driver       string `json:"driver"`
	Image        string `json:"image"`
}

// helper creates (but never starts) a container with the volume mounted at
// /data, so the archive API can read or write the volume's contents. This
// works with any image, even FROM scratch ones.
func (a *Agent) helper(ctx context.Context, op snapshotOp) (string, func(), error) {
	img := op.Image
	if img == "" {
		img = a.cfg.HelperImage
	}
	if err := a.ensureImage(ctx, img); err != nil {
		return "", nil, fmt.Errorf("helper image %s: %w", img, err)
	}
	if err := a.ensureVolume(ctx, op.DockerVolume, op.Driver, map[string]string{"launchit.managed": "true"}); err != nil {
		return "", nil, err
	}
	name := "lit-helper-" + strings.TrimPrefix(op.SnapshotID, "snap_") + fmt.Sprint(time.Now().UnixNano()%100000)
	id, err := a.dk.ContainerCreate(ctx, name, &docker.ContainerConfig{
		Image: img, Entrypoint: []string{"/bin/true"}, Labels: map[string]string{"launchit.helper": "true"},
		HostConfig: docker.HostConfig{Mounts: []docker.Mount{{Type: "volume", Source: op.DockerVolume, Target: "/data"}}, NetworkMode: "none"},
	})
	if err != nil {
		return "", nil, err
	}
	return id, func() { a.dk.ContainerRemove(context.Background(), id, true) }, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (a *Agent) snapshot(w http.ResponseWriter, r *http.Request) {
	var op snapshotOp
	if err := json.NewDecoder(r.Body).Decode(&op); err != nil || !strings.HasPrefix(op.DockerVolume, "lit-") {
		http.Error(w, "bad request", 400)
		return
	}
	ctx := r.Context()
	id, cleanup, err := a.helper(ctx, op)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer cleanup()
	tar, err := a.dk.ArchiveGet(ctx, id, "/data")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer tar.Close()
	cr := &countingReader{r: tar}
	req, _ := http.NewRequestWithContext(ctx, "PUT", strings.TrimRight(a.cfg.ServerURL, "/")+"/v1/agent/snapshots/"+op.SnapshotID, cr)
	req.Header.Set("Authorization", "Bearer "+a.cfg.JoinToken)
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		http.Error(w, "upload: "+err.Error(), 502)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		http.Error(w, "upload: "+resp.Status, 502)
		return
	}
	a.log.Info("volume snapshot uploaded", "volume", op.DockerVolume, "snapshot", op.SnapshotID, "bytes", cr.n)
	json.NewEncoder(w).Encode(map[string]int64{"bytes": cr.n})
}

func (a *Agent) restore(w http.ResponseWriter, r *http.Request) {
	var op snapshotOp
	if err := json.NewDecoder(r.Body).Decode(&op); err != nil || !strings.HasPrefix(op.DockerVolume, "lit-") {
		http.Error(w, "bad request", 400)
		return
	}
	ctx := r.Context()
	req, _ := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(a.cfg.ServerURL, "/")+"/v1/agent/snapshots/"+op.SnapshotID, nil)
	req.Header.Set("Authorization", "Bearer "+a.cfg.JoinToken)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		http.Error(w, "download snapshot: "+resp.Status, 502)
		return
	}
	// Restores always go into a fresh volume: leftover files in an existing
	// one would survive the archive extraction and corrupt the result.
	if exists, err := a.dk.VolumeExists(ctx, op.DockerVolume); err != nil {
		http.Error(w, err.Error(), 500)
		return
	} else if exists {
		if err := a.dk.VolumeRemove(ctx, op.DockerVolume); err != nil {
			http.Error(w, fmt.Sprintf("restore target %s already exists and is in use: %v", op.DockerVolume, err), 409)
			return
		}
		a.log.Warn("removed stale volume before restore", "volume", op.DockerVolume)
	}
	if op.Driver == "seaweedfs" && a.cfg.SeaweedMount != "" {
		os.RemoveAll(filepath.Join(a.cfg.SeaweedMount, op.DockerVolume))
	}
	id, cleanup, err := a.helper(ctx, op)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer cleanup()
	// The archive's top-level entry is "data/", so extracting at "/"
	// recreates the volume contents under the /data mount.
	if err := a.dk.ArchivePut(ctx, id, "/", resp.Body); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	a.log.Info("volume restored from snapshot", "volume", op.DockerVolume, "snapshot", op.SnapshotID)
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

func (a *Agent) deleteVolume(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !strings.HasPrefix(name, "lit-") {
		http.Error(w, "bad volume", 400)
		return
	}
	if err := a.dk.VolumeRemove(r.Context(), name); err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	w.WriteHeader(204)
}
