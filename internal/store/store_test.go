package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestStoreIntegration exercises the real queries against an EMPTY
// database: LAUNCHIT_TEST_STORE_DSN=postgres://.../launchit_test
func TestStoreIntegration(t *testing.T) {
	dsn := os.Getenv("LAUNCHIT_TEST_STORE_DSN")
	if dsn == "" {
		t.Skip("LAUNCHIT_TEST_STORE_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := st.Migrate(ctx); err != nil || n != 0 {
		t.Fatalf("second migrate: %d %v", n, err)
	}
	u, err := st.CreateUser(ctx, "t@example.com", "T", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := st.CreateToken(ctx, u.ID, "x")
	if got, err := st.UserByToken(ctx, tok); err != nil || got.ID != u.ID {
		t.Fatalf("token lookup: %v", err)
	}
	p, err := st.CreateProject(ctx, "p1", u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if role, _ := st.Role(ctx, p.ID, u.ID); role != "owner" {
		t.Fatalf("role %q", role)
	}
	n := &Node{Name: "n1", Address: "10.0.0.1", MemoryMB: 1000, Labels: map[string]string{"zone": "a"}, Version: "v0.1.0"}
	if joined, err := st.RegisterNode(ctx, n); err != nil || !joined || n.SubnetIndex != 1 {
		t.Fatalf("register: %v %v %d", joined, err, n.SubnetIndex)
	}
	if _, err := st.Heartbeat(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	v := &Volume{ProjectID: p.ID, Name: "data"}
	if err := st.CreateVolume(ctx, v, p.Name); err != nil {
		t.Fatal(err)
	}
	if want := DockerVolumeName(p.Name, v, 1); v.DockerName != want || !strings.Contains(want, strings.TrimPrefix(v.ID, "vol_")[:8]) {
		t.Fatalf("docker volume name %q, want %q with id suffix", v.DockerName, want)
	}
	a := &App{ProjectID: p.ID, Name: "web", Replicas: 2}
	a.Image, a.Port, a.MemoryMB = "nginx", 80, 64
	a.Env = map[string]string{"K": "V"}
	a.Domains = []string{"web.example.com"}
	a.Volumes = []VolumeMount{{Volume: "data", Path: "/data"}}
	if err := st.CreateApp(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := st.NewRelease(ctx, a, "first"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetApp(ctx, p.ID, "web")
	if err != nil || got.Release != 1 || got.Env["K"] != "V" || len(got.Volumes) != 1 || got.ParentAppID != nil || got.Status != "starting" {
		t.Fatalf("get app: %+v %v", got, err)
	}
	c := &Container{AppID: a.ID, Release: 1, NodeID: &n.ID, Slot: 1}
	if err := st.InsertContainer(ctx, c); err != nil {
		t.Fatal(err)
	}
	as, err := st.Assignments(ctx, n.ID)
	if err != nil || len(as) != 1 || as[0].VolumeNames["data"] != v.DockerName || as[0].Spec.Domains[0] != "web.example.com" {
		t.Fatalf("assignments: %+v %v", as, err)
	}
	if _, _, err := st.ApplyReport(ctx, n.ID, ContainerReport{ID: c.ID, DockerID: "d1", State: "running", IP: "10.210.1.2", HostPort: 30000, Health: "healthy", CPUPercent: 1.5, MemBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	eps, err := st.Endpoints(ctx)
	if err != nil || len(eps) != 1 || eps[0].HostPort != 30000 || eps[0].Domains[0] != "web.example.com" {
		t.Fatalf("endpoints: %+v %v", eps, err)
	}
	cs, err := st.ListContainers(ctx, ContainerFilter{AppID: a.ID, ActiveOnly: true})
	if err != nil || len(cs) != 1 || cs[0].NodeName != "n1" || cs[0].CPUPercent != 1.5 {
		t.Fatalf("containers: %+v %v", cs, err)
	}
	if err := st.AddEvent(ctx, &Event{Kind: "app.created", ProjectID: &p.ID, Message: "m", Data: map[string]any{"x": 1}}); err != nil {
		t.Fatal(err)
	}
	evs, err := st.ListEvents(ctx, []string{p.ID}, false, 10)
	if err != nil || len(evs) != 1 || evs[0].Data["x"].(float64) != 1 {
		t.Fatalf("events: %+v %v", evs, err)
	}
	if down, err := st.MarkStaleNodesDown(ctx, time.Hour); err != nil || len(down) != 0 {
		t.Fatalf("stale: %v %v", down, err)
	}
	us, err := st.ProjectUsage(ctx, p.ID, "")
	if err != nil || us.Containers != 2 || us.MemoryMB != 128 {
		t.Fatalf("usage: %+v %v", us, err)
	}
	// log history
	now := time.Now().UTC()
	lines := []LogLine{
		{At: now.Add(-2 * time.Second), AppID: a.ID, ContainerID: c.ID, Slot: 1, Release: 1, Node: "n1", Line: "starting up"},
		{At: now.Add(-time.Second), AppID: a.ID, ContainerID: c.ID, Slot: 1, Release: 1, Node: "n1", Line: "ERROR boom"},
		{At: now, AppID: "app_gone", ContainerID: "x", Node: "n1", Line: "dropped"},
	}
	if n, err := st.InsertLogs(ctx, lines); err != nil || n != 2 {
		t.Fatalf("insert logs: %d %v", n, err)
	}
	got2, err := st.QueryLogs(ctx, LogQuery{AppID: a.ID, Since: now.Add(-time.Minute), Grep: "error"})
	if err != nil || len(got2) != 1 || got2[0].Line != "ERROR boom" {
		t.Fatalf("query logs: %+v %v", got2, err)
	}
	cur, err := st.LogCursor(ctx, "n1")
	if err != nil || !cur[c.ID].Equal(now.Add(-time.Second).Truncate(time.Microsecond)) {
		t.Fatalf("cursor: %v %v", cur, err)
	}
	// metric history
	if err := st.RecordMetrics(ctx); err != nil {
		t.Fatal(err)
	}
	pts, err := st.AppMetrics(ctx, a.ID, now.Add(-time.Hour), 60)
	if err != nil || len(pts) != 1 || pts[0].Running != 1 || pts[0].CPUPercent != 1.5 {
		t.Fatalf("metrics: %+v %v", pts, err)
	}
	if _, _, err := st.PruneHistory(ctx, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	// certs
	if err := st.PutCert(ctx, "example.com+rsa", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if b, err := st.GetCert(ctx, "example.com+rsa"); err != nil || len(b) != 3 {
		t.Fatalf("cert: %v %v", b, err)
	}
	if _, err := st.GetCert(ctx, "nope"); err != ErrNotFound {
		t.Fatalf("missing cert: %v", err)
	}
	// network policy
	ips, err := st.ProjectIPs(ctx)
	if err != nil || len(ips["p1"]) != 1 || ips["p1"][0] != "10.210.1.2" {
		t.Fatalf("project ips: %v %v", ips, err)
	}
	// snapshots record their backend
	sn := &Snapshot{VolumeID: v.ID, DockerName: v.DockerName, Store: "s3"}
	if err := st.CreateSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	if g, err := st.GetSnapshot(ctx, sn.ID); err != nil || g.Store != "s3" {
		t.Fatalf("snapshot store: %+v %v", g, err)
	}
	b, err := st.Backup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Restore(ctx, b); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetApp(ctx, p.ID, "web"); err != nil || got.Release != 1 {
		t.Fatalf("after restore: %v", err)
	}
	if _, err := st.CreateProject(ctx, "p1", ""); err == nil {
		t.Fatal("expected duplicate project error")
	}
}
