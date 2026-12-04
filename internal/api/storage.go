package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/store"
)

func (s *Server) listVolumes(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "viewer")
	if p == nil {
		return
	}
	vs, err := s.Store.ListVolumes(r.Context(), p.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if vs == nil {
		vs = []store.Volume{}
	}
	writeJSON(w, 200, vs)
}

func (s *Server) createVolume(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	var in struct {
		Name   string `json:"name"`
		Driver string `json:"driver"`
		SizeMB int    `json:"size_mb"`
	}
	if err := decode(r, &in); err != nil || !validName(in.Name) {
		errJSON(w, 400, "invalid volume name")
		return
	}
	if in.Driver == "" {
		in.Driver = "local"
	}
	if in.Driver != "local" && in.Driver != "seaweedfs" {
		errJSON(w, 400, "driver must be local or seaweedfs")
		return
	}
	v := &store.Volume{ProjectID: p.ID, Name: in.Name, Driver: in.Driver, SizeMB: in.SizeMB}
	if err := s.Store.CreateVolume(r.Context(), v, p.Name); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "volume.created", p.ID, v.Name, fmt.Sprintf("volume %s (%s) created", v.Name, v.Driver), nil)
	writeJSON(w, 201, v)
}

// appsUsing lists apps in the project that mount the volume.
func (s *Server) appsUsing(ctx context.Context, projectID, volume string) []store.App {
	apps, _ := s.Store.ListApps(ctx, projectID)
	var out []store.App
	for _, a := range apps {
		for _, m := range a.Volumes {
			if m.Volume == volume {
				out = append(out, a)
				break
			}
		}
	}
	return out
}

// volumeNode picks the node that holds (or can reach) a volume.
func (s *Server) volumeNode(ctx context.Context, v *store.Volume) (string, error) {
	if v.NodeID != nil {
		return *v.NodeID, nil
	}
	if v.Driver == "local" {
		return "", fmt.Errorf("volume %s has not been used by any container yet", v.Name)
	}
	nodes, err := s.Store.ListNodes(ctx)
	if err != nil {
		return "", err
	}
	for _, n := range nodes {
		if n.Status == "ready" {
			return n.ID, nil
		}
	}
	return "", fmt.Errorf("no ready node available")
}

func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	v, err := s.Store.GetVolume(r.Context(), p.ID, r.PathValue("volume"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if users := s.appsUsing(r.Context(), p.ID, v.Name); len(users) > 0 {
		errJSON(w, 409, "volume is mounted by app %s", users[0].Name)
		return
	}
	if nodeID, err := s.volumeNode(r.Context(), v); err == nil {
		for g := 1; g <= v.Generation; g++ {
			name := store.DockerVolumeName(p.Name, v, g)
			if resp, err := s.agentRequest(r.Context(), nodeID, "DELETE", "/volume", url.Values{"name": {name}}, nil); err == nil {
				resp.Body.Close()
			}
		}
	}
	if sns, err := s.Store.ListSnapshots(r.Context(), v.ID); err == nil {
		for _, sn := range sns {
			if st, err := s.snapshotBackend(sn.Store); err == nil {
				st.Delete(r.Context(), snapshotKey(sn.ID))
			}
		}
	}
	if err := s.Store.DeleteVolume(r.Context(), v.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "volume.deleted", p.ID, v.Name, "volume "+v.Name+" deleted", nil)
	w.WriteHeader(204)
}

func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "viewer")
	if p == nil {
		return
	}
	v, err := s.Store.GetVolume(r.Context(), p.ID, r.PathValue("volume"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sns, err := s.Store.ListSnapshots(r.Context(), v.ID)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if sns == nil {
		sns = []store.Snapshot{}
	}
	writeJSON(w, 200, sns)
}

// helperImage picks an image that is already present on the volume's node
// (the image of an app that mounts it) to create the throwaway container
// used for archive copy. Empty means "agent default".
func (s *Server) helperImage(ctx context.Context, projectID, volume string) string {
	for _, a := range s.appsUsing(ctx, projectID, volume) {
		if a.Release > 0 {
			if rel, err := s.Store.GetRelease(ctx, a.ID, a.Release); err == nil {
				return rel.Image
			}
		}
	}
	return ""
}

type snapshotOp struct {
	SnapshotID   string `json:"snapshot_id"`
	DockerVolume string `json:"docker_volume"`
	Driver       string `json:"driver"`
	Image        string `json:"image"`
}

func (s *Server) createSnapshot(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	ctx := r.Context()
	v, err := s.Store.GetVolume(ctx, p.ID, r.PathValue("volume"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	decode(r, &in)
	nodeID, err := s.volumeNode(ctx, v)
	if err != nil {
		errJSON(w, 409, "%v", err)
		return
	}
	sn := &store.Snapshot{VolumeID: v.ID, DockerName: v.DockerName, Note: in.Note, Store: s.SnapshotStore}
	if err := s.Store.CreateSnapshot(ctx, sn); err != nil {
		s.storeErr(w, err)
		return
	}
	op := snapshotOp{SnapshotID: sn.ID, DockerVolume: v.DockerName, Driver: v.Driver, Image: s.helperImage(ctx, p.ID, v.Name)}
	run := func(ctx context.Context) error {
		body, _ := json.Marshal(op)
		resp, err := s.agentRequest(ctx, nodeID, "POST", "/snapshot", nil, bytes.NewReader(body))
		if err != nil {
			s.Store.FinishSnapshot(ctx, sn.ID, "failed", 0, err.Error())
			s.Bus.Emit(ctx, "snapshot.failed", p.ID, v.Name, fmt.Sprintf("snapshot of %s failed: %v", v.Name, err), nil)
			return err
		}
		defer resp.Body.Close()
		var out struct {
			Bytes int64 `json:"bytes"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		s.Store.FinishSnapshot(ctx, sn.ID, "ready", out.Bytes, "")
		s.Bus.Emit(ctx, "snapshot.created", p.ID, v.Name, fmt.Sprintf("snapshot %s of %s created (%d bytes)", sn.ID, v.Name, out.Bytes), map[string]any{"snapshot_id": sn.ID})
		return nil
	}
	if r.URL.Query().Get("wait") == "true" {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
		defer cancel()
		if err := run(cctx); err != nil {
			errJSON(w, 502, "%v", err)
			return
		}
		sn, _ = s.Store.GetSnapshot(ctx, sn.ID)
		writeJSON(w, 201, sn)
		return
	}
	go func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		run(cctx)
	}()
	writeJSON(w, 202, sn)
}

// restoreSnapshot restores into a *new* docker volume generation and rolls
// every app that mounts the volume onto it. The previous generation is
// kept, so a restore can itself be undone by restoring another snapshot.
func (s *Server) restoreSnapshot(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	ctx := r.Context()
	v, err := s.Store.GetVolume(ctx, p.ID, r.PathValue("volume"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sn, err := s.Store.GetSnapshot(ctx, r.PathValue("snapshot"))
	if err != nil || sn.VolumeID != v.ID {
		errJSON(w, 404, "snapshot not found for this volume")
		return
	}
	if sn.Status != "ready" {
		errJSON(w, 409, "snapshot is %s", sn.Status)
		return
	}
	nodeID, err := s.volumeNode(ctx, v)
	if err != nil {
		errJSON(w, 409, "%v", err)
		return
	}
	next := store.DockerVolumeName(p.Name, v, v.Generation+1)
	op := snapshotOp{SnapshotID: sn.ID, DockerVolume: next, Driver: v.Driver, Image: s.helperImage(ctx, p.ID, v.Name)}
	body, _ := json.Marshal(op)
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
	defer cancel()
	resp, err := s.agentRequest(cctx, nodeID, "POST", "/restore", nil, bytes.NewReader(body))
	if err != nil {
		errJSON(w, 502, "restore failed: %v", err)
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err := s.Store.NextGeneration(ctx, v, p.Name); err != nil {
		s.storeErr(w, err)
		return
	}
	var rolled []string
	for _, a := range s.appsUsing(ctx, p.ID, v.Name) {
		if a.Release == 0 {
			continue
		}
		a := a
		if rel, err := s.Store.NewRelease(ctx, &a, "restore "+v.Name+" from "+sn.ID); err == nil {
			rolled = append(rolled, fmt.Sprintf("%s v%d", a.Name, rel.Version))
		}
	}
	s.Bus.Emit(ctx, "snapshot.restored", p.ID, v.Name, fmt.Sprintf("volume %s restored from %s (generation %d); redeploying %v", v.Name, sn.ID, v.Generation, rolled), nil)
	s.kick()
	writeJSON(w, 200, map[string]any{"volume": v, "redeployed": rolled})
}

func (s *Server) deleteSnapshot(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.project(w, r, u, "member")
	if p == nil {
		return
	}
	v, err := s.Store.GetVolume(r.Context(), p.ID, r.PathValue("volume"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	sn, err := s.Store.GetSnapshot(r.Context(), r.PathValue("snapshot"))
	if err != nil || sn.VolumeID != v.ID {
		errJSON(w, 404, "snapshot not found for this volume")
		return
	}
	if st, err := s.snapshotBackend(sn.Store); err == nil {
		if err := st.Delete(r.Context(), snapshotKey(sn.ID)); err != nil {
			errJSON(w, 502, "deleting archive: %v", err)
			return
		}
	}
	if err := s.Store.DeleteSnapshot(r.Context(), sn.ID); err != nil {
		s.storeErr(w, err)
		return
	}
	s.Bus.Emit(r.Context(), "snapshot.deleted", p.ID, v.Name, fmt.Sprintf("snapshot %s of %s deleted", sn.ID, v.Name), nil)
	w.WriteHeader(204)
}

// agentImage lets nodes pull images built on the control plane without a
// registry (docker save | docker load over the API).
func (s *Server) agentImage(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("ref")
	if s.Docker == nil || !strings.Contains(ref, "lit/") {
		errJSON(w, 404, "image not served by control plane")
		return
	}
	rc, err := s.Docker.ImageSave(r.Context(), ref)
	if err != nil {
		errJSON(w, 404, "%v", err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/x-tar")
	io.Copy(w, rc)
}
