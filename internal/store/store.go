// Package store is the PostgreSQL-backed source of truth for desired and
// observed state: projects, users, nodes, apps, releases, containers,
// volumes, snapshots, builds and events.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/pg"
)

// ErrNotFound is returned when a lookup matches nothing.
var ErrNotFound = errors.New("not found")

type Store struct {
	DB *pg.DB
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := pg.Open(ctx, dsn, 16)
	if err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

func notFound(err error) error {
	if errors.Is(err, pg.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Migrate applies pending schema migrations under an advisory lock so that
// several control-plane replicas can start simultaneously.
func (s *Store) Migrate(ctx context.Context) (int, error) {
	applied := 0
	err := s.DB.WithTx(ctx, func(tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(727001)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		var cur int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM schema_migrations`).Scan(&cur); err != nil {
			return err
		}
		for i := cur; i < len(migrations); i++ {
			if err := tx.ExecScript(ctx, migrations[i]); err != nil {
				return fmt.Errorf("migration %d: %w", i+1, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, i+1); err != nil {
				return err
			}
			applied++
		}
		return nil
	})
	return applied, err
}

func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.DB.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM schema_migrations`).Scan(&v)
	return v, err
}

// ---- settings -----------------------------------------------------------------

func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.DB.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
	return v, notFound(err)
}

// EnsureSetting stores value if key is unset and returns the stored value.
func (s *Store) EnsureSetting(ctx context.Context, key, value string) (string, error) {
	if _, err := s.DB.Exec(ctx, `INSERT INTO settings (key,value) VALUES ($1,$2) ON CONFLICT (key) DO NOTHING`, key, value); err != nil {
		return "", err
	}
	return s.Setting(ctx, key)
}

// ---- users & tokens --------------------------------------------------------------

func (s *Store) CreateUser(ctx context.Context, email, name string, admin bool) (*User, error) {
	u := &User{ID: NewID("usr"), Email: strings.ToLower(email), Name: name, IsAdmin: admin}
	err := s.DB.QueryRow(ctx, `INSERT INTO users (id,email,name,is_admin) VALUES ($1,$2,$3,$4) RETURNING created_at`,
		u.ID, u.Email, u.Name, u.IsAdmin).Scan(&u.CreatedAt)
	return u, err
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	u := &User{}
	err := s.DB.QueryRow(ctx, `SELECT id,email,name,is_admin,created_at FROM users WHERE email=$1`, strings.ToLower(email)).
		Scan(&u.ID, &u.Email, &u.Name, &u.IsAdmin, &u.CreatedAt)
	return u, notFound(err)
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.DB.Query(ctx, `SELECT id,email,name,is_admin,created_at FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.IsAdmin, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

// CreateToken issues a new API token and returns the raw value (shown once).
func (s *Store) CreateToken(ctx context.Context, userID, name string) (string, error) {
	raw := "lit_" + NewSecret()
	_, err := s.DB.Exec(ctx, `INSERT INTO tokens (id,user_id,name,token_hash) VALUES ($1,$2,$3,$4)`,
		NewID("tok"), userID, name, HashToken(raw))
	return raw, err
}

func (s *Store) UserByToken(ctx context.Context, raw string) (*User, error) {
	u := &User{}
	err := s.DB.QueryRow(ctx, `UPDATE tokens t SET last_used_at=now() FROM users u
		WHERE t.token_hash=$1 AND u.id=t.user_id
		RETURNING u.id,u.email,u.name,u.is_admin,u.created_at`, HashToken(raw)).
		Scan(&u.ID, &u.Email, &u.Name, &u.IsAdmin, &u.CreatedAt)
	return u, notFound(err)
}

// ---- projects & IAM ------------------------------------------------------------------

func (s *Store) CreateProject(ctx context.Context, name, ownerID string) (*Project, error) {
	p := &Project{ID: NewID("prj"), Name: name}
	err := s.DB.WithTx(ctx, func(tx *pg.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO projects (id,name) VALUES ($1,$2) RETURNING created_at`, p.ID, name).Scan(&p.CreatedAt); err != nil {
			return err
		}
		if ownerID != "" {
			_, err := tx.Exec(ctx, `INSERT INTO memberships (project_id,user_id,role) VALUES ($1,$2,'owner')`, p.ID, ownerID)
			return err
		}
		return nil
	})
	return p, err
}

const projectCols = `p.id,p.name,p.quota_max_apps,p.quota_max_containers,p.quota_max_memory_mb,p.created_at`

func scanProject(r interface{ Scan(...any) error }, extra ...any) (*Project, error) {
	p := &Project{}
	dst := append([]any{&p.ID, &p.Name, &p.QuotaMaxApps, &p.QuotaMaxContainers, &p.QuotaMaxMemoryMB, &p.CreatedAt}, extra...)
	return p, r.Scan(dst...)
}

func (s *Store) ProjectByName(ctx context.Context, name string) (*Project, error) {
	p, err := scanProject(s.DB.QueryRow(ctx, `SELECT `+projectCols+` FROM projects p WHERE p.name=$1`, name))
	return p, notFound(err)
}

func (s *Store) ProjectByID(ctx context.Context, id string) (*Project, error) {
	p, err := scanProject(s.DB.QueryRow(ctx, `SELECT `+projectCols+` FROM projects p WHERE p.id=$1`, id))
	return p, notFound(err)
}

// ListProjects returns all projects (admin) or those the user belongs to.
func (s *Store) ListProjects(ctx context.Context, u *User) ([]Project, error) {
	var rows *pg.Rows
	var err error
	if u.IsAdmin {
		rows, err = s.DB.Query(ctx, `SELECT `+projectCols+`, coalesce(m.role,'admin') FROM projects p
			LEFT JOIN memberships m ON m.project_id=p.id AND m.user_id=$1 ORDER BY p.name`, u.ID)
	} else {
		rows, err = s.DB.Query(ctx, `SELECT `+projectCols+`, m.role FROM projects p
			JOIN memberships m ON m.project_id=p.id AND m.user_id=$1 ORDER BY p.name`, u.ID)
	}
	if err != nil {
		return nil, err
	}
	var out []Project
	for rows.Next() {
		var role string
		p, err := scanProject(rows, &role)
		if err != nil {
			return nil, err
		}
		p.Role = role
		out = append(out, *p)
	}
	return out, nil
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM projects WHERE id=$1`, id)
	return err
}

func (s *Store) SetQuotas(ctx context.Context, id string, apps, containers, memMB int) error {
	_, err := s.DB.Exec(ctx, `UPDATE projects SET quota_max_apps=$2, quota_max_containers=$3, quota_max_memory_mb=$4 WHERE id=$1`, id, apps, containers, memMB)
	return err
}

// Role returns the user's role in a project ("" if none).
func (s *Store) Role(ctx context.Context, projectID, userID string) (string, error) {
	var r string
	err := s.DB.QueryRow(ctx, `SELECT role FROM memberships WHERE project_id=$1 AND user_id=$2`, projectID, userID).Scan(&r)
	if errors.Is(err, pg.ErrNoRows) {
		return "", nil
	}
	return r, err
}

func (s *Store) SetMember(ctx context.Context, projectID, userID, role string) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO memberships (project_id,user_id,role) VALUES ($1,$2,$3)
		ON CONFLICT (project_id,user_id) DO UPDATE SET role=EXCLUDED.role`, projectID, userID, role)
	return err
}

func (s *Store) RemoveMember(ctx context.Context, projectID, userID string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM memberships WHERE project_id=$1 AND user_id=$2`, projectID, userID)
	return err
}

func (s *Store) ListMembers(ctx context.Context, projectID string) ([]Member, error) {
	rows, err := s.DB.Query(ctx, `SELECT u.id,u.email,m.role FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.project_id=$1 ORDER BY u.email`, projectID)
	if err != nil {
		return nil, err
	}
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// Usage is a project's current resource consumption, for quota checks.
type Usage struct {
	Apps       int `json:"apps"`
	Containers int `json:"containers"`
	MemoryMB   int `json:"memory_mb"`
}

func (s *Store) ProjectUsage(ctx context.Context, projectID, excludeAppID string) (Usage, error) {
	var u Usage
	err := s.DB.QueryRow(ctx, `SELECT count(*), coalesce(sum(replicas),0), coalesce(sum(replicas*memory_mb),0)
		FROM apps WHERE project_id=$1 AND id<>$2`, projectID, excludeAppID).Scan(&u.Apps, &u.Containers, &u.MemoryMB)
	return u, err
}

// ---- nodes -------------------------------------------------------------------------

const nodeCols = `n.id,n.name,n.address,n.agent_url,n.subnet_index,n.wg_public_key,n.wg_endpoint,n.cpus,n.memory_mb,n.labels,n.status,n.version,n.last_heartbeat,n.joined_at`

func scanNode(r interface{ Scan(...any) error }, extra ...any) (*Node, error) {
	n := &Node{}
	dst := append([]any{&n.ID, &n.Name, &n.Address, &n.AgentURL, &n.SubnetIndex, &n.WGPublicKey, &n.WGEndpoint,
		&n.CPUs, &n.MemoryMB, &n.Labels, &n.Status, &n.Version, &n.LastHeartbeat, &n.JoinedAt}, extra...)
	err := r.Scan(dst...)
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	return n, err
}

// RegisterNode inserts or refreshes a node by name. A new node gets the
// lowest free subnet index (used for its container subnet on the mesh).
// joined reports whether the node is new.
func (s *Store) RegisterNode(ctx context.Context, n *Node) (joined bool, err error) {
	err = s.DB.WithTx(ctx, func(tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(727002)`); err != nil {
			return err
		}
		var id string
		var idx int
		err := tx.QueryRow(ctx, `SELECT id, subnet_index FROM nodes WHERE name=$1`, n.Name).Scan(&id, &idx)
		if errors.Is(err, pg.ErrNoRows) {
			joined = true
			n.ID = NewID("node")
			if err := tx.QueryRow(ctx, `SELECT coalesce(min(i),1) FROM generate_series(1,250) i
				WHERE i NOT IN (SELECT subnet_index FROM nodes)`).Scan(&n.SubnetIndex); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO nodes (id,name,address,agent_url,subnet_index,wg_public_key,wg_endpoint,cpus,memory_mb,labels,version)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
				n.ID, n.Name, n.Address, n.AgentURL, n.SubnetIndex, n.WGPublicKey, n.WGEndpoint, n.CPUs, n.MemoryMB, n.Labels, n.Version)
			return err
		} else if err != nil {
			return err
		}
		n.ID, n.SubnetIndex = id, idx
		var prev string
		if err := tx.QueryRow(ctx, `SELECT status FROM nodes WHERE id=$1`, id).Scan(&prev); err != nil {
			return err
		}
		joined = prev == "down"
		_, err = tx.Exec(ctx, `UPDATE nodes SET address=$2, agent_url=$3, wg_public_key=$4, wg_endpoint=$5, cpus=$6, memory_mb=$7,
			labels=$8, version=$9, last_heartbeat=now(), status=CASE WHEN status='draining' THEN 'draining' ELSE 'ready' END WHERE id=$1`,
			id, n.Address, n.AgentURL, n.WGPublicKey, n.WGEndpoint, n.CPUs, n.MemoryMB, n.Labels, n.Version)
		return err
	})
	return joined, err
}

// Heartbeat refreshes liveness; returns true if the node was down and is now back.
func (s *Store) Heartbeat(ctx context.Context, nodeID string) (bool, error) {
	var was string
	err := s.DB.QueryRow(ctx, `UPDATE nodes n SET last_heartbeat=now(),
		status=CASE WHEN n.status='down' THEN 'ready' ELSE n.status END
		FROM (SELECT status FROM nodes WHERE id=$1) old WHERE n.id=$1 RETURNING old.status`, nodeID).Scan(&was)
	return was == "down", notFound(err)
}

func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+nodeCols+`,
		(SELECT count(*) FROM containers c WHERE c.node_id=n.id AND c.desired_state='running'),
		(SELECT coalesce(sum(a.memory_mb),0) FROM containers c JOIN apps a ON a.id=c.app_id WHERE c.node_id=n.id AND c.desired_state='running')
		FROM nodes n ORDER BY n.name`)
	if err != nil {
		return nil, err
	}
	var out []Node
	for rows.Next() {
		var cnt, mem int
		n, err := scanNode(rows, &cnt, &mem)
		if err != nil {
			return nil, err
		}
		n.Containers, n.ReservedMemMB = cnt, mem
		out = append(out, *n)
	}
	return out, nil
}

func (s *Store) GetNode(ctx context.Context, idOrName string) (*Node, error) {
	n, err := scanNode(s.DB.QueryRow(ctx, `SELECT `+nodeCols+` FROM nodes n WHERE n.id=$1 OR n.name=$1`, idOrName))
	return n, notFound(err)
}

func (s *Store) SetNodeStatus(ctx context.Context, id, status string) error {
	_, err := s.DB.Exec(ctx, `UPDATE nodes SET status=$2 WHERE id=$1`, id, status)
	return err
}

func (s *Store) DeleteNode(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM nodes WHERE id=$1`, id)
	return err
}

// MarkStaleNodesDown flips ready/draining nodes without a recent heartbeat to down.
func (s *Store) MarkStaleNodesDown(ctx context.Context, after time.Duration) ([]Node, error) {
	rows, err := s.DB.Query(ctx, `UPDATE nodes n SET status='down' WHERE status<>'down' AND last_heartbeat < now() - make_interval(secs => $1)
		RETURNING `+nodeCols, after.Seconds())
	if err != nil {
		return nil, err
	}
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *n)
	}
	return out, nil
}

// ---- apps & releases --------------------------------------------------------------------

const appCols = `a.id,a.project_id,p.name,a.name,a.image,a.cmd,a.env,a.port,a.replicas,a.cpu_millis,a.memory_mb,a.domains,a.health_path,
a.volumes,a.placement,a.strategy,a.release,a.git_repo,a.git_branch,a.webhook_secret,a.previews,a.parent_app_id,a.template,a.created_at,a.updated_at,
(SELECT count(*) FROM containers c WHERE c.app_id=a.id AND c.desired_state='running' AND c.actual_state='running' AND c.release=a.release),
(SELECT count(*) FROM containers c WHERE c.app_id=a.id AND c.desired_state='running' AND c.actual_state='running')`

func scanApp(r interface{ Scan(...any) error }) (*App, error) {
	a := &App{}
	err := r.Scan(&a.ID, &a.ProjectID, &a.Project, &a.Name, &a.Image, &a.Cmd, &a.Env, &a.Port, &a.Replicas, &a.CPUMillis, &a.MemoryMB,
		&a.Domains, &a.HealthPath, &a.Volumes, &a.Placement, &a.Strategy, &a.Release, &a.GitRepo, &a.GitBranch, &a.WebhookSecret,
		&a.Previews, &a.ParentAppID, &a.Template, &a.CreatedAt, &a.UpdatedAt, &a.Running, &a.Serving)
	if err != nil {
		return a, err
	}
	a.normalize()
	switch {
	case a.Release == 0:
		a.Status = "awaiting-deploy"
	case a.Replicas == 0:
		a.Status = "stopped"
	case a.Running >= a.Replicas:
		a.Status = "running"
	case a.Serving > a.Running:
		a.Status = "deploying"
	case a.Running == 0:
		a.Status = "starting"
	default:
		a.Status = "degraded"
	}
	return a, nil
}

func (a *App) normalize() {
	if a.Env == nil {
		a.Env = map[string]string{}
	}
	if a.Cmd == nil {
		a.Cmd = []string{}
	}
	if a.Domains == nil {
		a.Domains = []string{}
	}
	if a.Volumes == nil {
		a.Volumes = []VolumeMount{}
	}
	if a.Placement == nil {
		a.Placement = map[string]string{}
	}
}

func (s *Store) CreateApp(ctx context.Context, a *App) error {
	a.ID = NewID("app")
	if a.Strategy == "" {
		a.Strategy = "rolling"
	}
	if a.WebhookSecret == "" {
		a.WebhookSecret = NewSecret()[:32]
	}
	a.normalize()
	_, err := s.DB.Exec(ctx, `INSERT INTO apps (id,project_id,name,image,cmd,env,port,replicas,cpu_millis,memory_mb,domains,health_path,volumes,placement,
		strategy,git_repo,git_branch,webhook_secret,previews,parent_app_id,template)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
		a.ID, a.ProjectID, a.Name, a.Image, a.Cmd, a.Env, a.Port, a.Replicas, a.CPUMillis, a.MemoryMB, a.Domains, a.HealthPath, a.Volumes,
		a.Placement, a.Strategy, a.GitRepo, a.GitBranch, a.WebhookSecret, a.Previews, a.ParentAppID, a.Template)
	return err
}

// UpdateApp writes all mutable fields (spec changes do not take effect
// until NewRelease is called).
func (s *Store) UpdateApp(ctx context.Context, a *App) error {
	a.normalize()
	_, err := s.DB.Exec(ctx, `UPDATE apps SET image=$2,cmd=$3,env=$4,port=$5,replicas=$6,cpu_millis=$7,memory_mb=$8,domains=$9,health_path=$10,
		volumes=$11,placement=$12,strategy=$13,git_repo=$14,git_branch=$15,previews=$16,updated_at=now() WHERE id=$1`,
		a.ID, a.Image, a.Cmd, a.Env, a.Port, a.Replicas, a.CPUMillis, a.MemoryMB, a.Domains, a.HealthPath, a.Volumes, a.Placement,
		a.Strategy, a.GitRepo, a.GitBranch, a.Previews)
	return err
}

func (s *Store) SetReplicas(ctx context.Context, appID string, n int) error {
	_, err := s.DB.Exec(ctx, `UPDATE apps SET replicas=$2, updated_at=now() WHERE id=$1`, appID, n)
	return err
}

func (s *Store) GetApp(ctx context.Context, projectID, name string) (*App, error) {
	a, err := scanApp(s.DB.QueryRow(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id WHERE a.project_id=$1 AND a.name=$2`, projectID, name))
	return a, notFound(err)
}

func (s *Store) GetAppByID(ctx context.Context, id string) (*App, error) {
	a, err := scanApp(s.DB.QueryRow(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id WHERE a.id=$1`, id))
	return a, notFound(err)
}

// ListApps lists apps in a project, or all apps when projectID is "".
func (s *Store) ListApps(ctx context.Context, projectID string) ([]App, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id
		WHERE $1='' OR a.project_id=$1 ORDER BY p.name, a.name`, projectID)
	if err != nil {
		return nil, err
	}
	var out []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, nil
}

func (s *Store) ListPreviews(ctx context.Context, parentID string) ([]App, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+appCols+` FROM apps a JOIN projects p ON p.id=a.project_id WHERE a.parent_app_id=$1 ORDER BY a.name`, parentID)
	if err != nil {
		return nil, err
	}
	var out []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, nil
}

func (s *Store) DeleteApp(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM apps WHERE id=$1`, id)
	return err
}

// NewRelease snapshots the app's current spec as a new release and makes
// it current. The reconciler then rolls containers to it.
func (s *Store) NewRelease(ctx context.Context, a *App, desc string) (*Release, error) {
	r := &Release{AppID: a.ID, Image: a.Image, Spec: a.AppSpec, Description: desc}
	err := s.DB.WithTx(ctx, func(tx *pg.Tx) error {
		if err := tx.QueryRow(ctx, `UPDATE apps SET release=release+1, updated_at=now() WHERE id=$1 RETURNING release`, a.ID).Scan(&r.Version); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO releases (app_id,version,image,spec,description) VALUES ($1,$2,$3,$4,$5) RETURNING created_at`,
			a.ID, r.Version, r.Image, r.Spec, desc).Scan(&r.CreatedAt)
	})
	a.Release = r.Version
	return r, err
}

func (s *Store) ListReleases(ctx context.Context, appID string) ([]Release, error) {
	rows, err := s.DB.Query(ctx, `SELECT app_id,version,image,spec,description,created_at FROM releases WHERE app_id=$1 ORDER BY version DESC`, appID)
	if err != nil {
		return nil, err
	}
	var out []Release
	for rows.Next() {
		var r Release
		if err := rows.Scan(&r.AppID, &r.Version, &r.Image, &r.Spec, &r.Description, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) GetRelease(ctx context.Context, appID string, version int) (*Release, error) {
	r := &Release{}
	err := s.DB.QueryRow(ctx, `SELECT app_id,version,image,spec,description,created_at FROM releases WHERE app_id=$1 AND version=$2`, appID, version).
		Scan(&r.AppID, &r.Version, &r.Image, &r.Spec, &r.Description, &r.CreatedAt)
	return r, notFound(err)
}

// ---- containers -------------------------------------------------------------------------

const containerCols = `c.id,c.app_id,c.release,c.node_id,c.slot,c.desired_state,c.actual_state,c.docker_id,c.ip,c.host_port,c.health,
c.restart_count,c.error,c.cpu_percent,c.mem_bytes,c.created_at,c.updated_at,coalesce(n.name,''),a.name`

func scanContainer(r interface{ Scan(...any) error }, extra ...any) (*Container, error) {
	c := &Container{}
	dst := append([]any{&c.ID, &c.AppID, &c.Release, &c.NodeID, &c.Slot, &c.DesiredState, &c.ActualState, &c.DockerID, &c.IP, &c.HostPort,
		&c.Health, &c.RestartCount, &c.Error, &c.CPUPercent, &c.MemBytes, &c.CreatedAt, &c.UpdatedAt, &c.NodeName, &c.AppName}, extra...)
	return c, r.Scan(dst...)
}

// ContainerFilter selects containers; empty fields match everything.
type ContainerFilter struct {
	AppID, NodeID, ProjectID string
	ActiveOnly               bool // desired_state = running
}

func (s *Store) ListContainers(ctx context.Context, f ContainerFilter) ([]Container, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+containerCols+` FROM containers c JOIN apps a ON a.id=c.app_id LEFT JOIN nodes n ON n.id=c.node_id
		WHERE ($1='' OR c.app_id=$1) AND ($2='' OR c.node_id=$2) AND ($3='' OR a.project_id=$3) AND (NOT $4 OR c.desired_state='running')
		ORDER BY a.name, c.slot, c.created_at`, f.AppID, f.NodeID, f.ProjectID, f.ActiveOnly)
	if err != nil {
		return nil, err
	}
	var out []Container
	for rows.Next() {
		c, err := scanContainer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, nil
}

func (s *Store) InsertContainer(ctx context.Context, c *Container) error {
	c.ID = NewID("ctr")
	c.DesiredState, c.ActualState = "running", "pending"
	_, err := s.DB.Exec(ctx, `INSERT INTO containers (id,app_id,release,node_id,slot,error) VALUES ($1,$2,$3,$4,$5,$6)`,
		c.ID, c.AppID, c.Release, c.NodeID, c.Slot, c.Error)
	return err
}

// MarkRemoved asks the owning agent to remove the container.
func (s *Store) MarkRemoved(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `UPDATE containers SET desired_state='removed', updated_at=now() WHERE id=$1`, id)
	return err
}

func (s *Store) DeleteContainer(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM containers WHERE id=$1`, id)
	return err
}

// ContainerReport is the observed state of one container from an agent.
type ContainerReport struct {
	ID           string  `json:"id"`
	DockerID     string  `json:"docker_id"`
	State        string  `json:"state"` // running|exited|created|removed|failed|...
	IP           string  `json:"ip"`
	HostPort     int     `json:"host_port"`
	Health       string  `json:"health"`
	RestartCount int     `json:"restart_count"`
	Error        string  `json:"error"`
	CPUPercent   float64 `json:"cpu_percent"`
	MemBytes     int64   `json:"mem_bytes"`
}

// ApplyReport records an agent's observation. It returns the previous
// actual state so callers can emit transition events. Rows the agent
// reports as removed while desired=removed are deleted.
func (s *Store) ApplyReport(ctx context.Context, nodeID string, r ContainerReport) (prev string, appID string, err error) {
	err = s.DB.QueryRow(ctx, `SELECT actual_state, app_id FROM containers WHERE id=$1 AND node_id=$2`, r.ID, nodeID).Scan(&prev, &appID)
	if err != nil {
		return "", "", notFound(err)
	}
	if r.State == "removed" {
		_, err = s.DB.Exec(ctx, `DELETE FROM containers WHERE id=$1 AND desired_state='removed'`, r.ID)
		if err == nil {
			_, err = s.DB.Exec(ctx, `UPDATE containers SET actual_state='removed', docker_id='', updated_at=now() WHERE id=$1`, r.ID)
		}
		return prev, appID, err
	}
	_, err = s.DB.Exec(ctx, `UPDATE containers SET docker_id=$2, actual_state=$3, ip=$4, host_port=$5, health=$6, restart_count=$7, error=$8,
		cpu_percent=$9, mem_bytes=$10, updated_at=now() WHERE id=$1`,
		r.ID, r.DockerID, r.State, r.IP, r.HostPort, r.Health, r.RestartCount, r.Error, r.CPUPercent, r.MemBytes)
	return prev, appID, err
}

// Assignment is everything an agent needs to run one container.
type Assignment struct {
	ContainerID  string            `json:"container_id"`
	DesiredState string            `json:"desired_state"`
	DockerID     string            `json:"docker_id"`
	AppID        string            `json:"app_id"`
	App          string            `json:"app"`
	Project      string            `json:"project"`
	Release      int               `json:"release"`
	Slot         int               `json:"slot"`
	Spec         AppSpec           `json:"spec"`
	VolumeNames  map[string]string `json:"volume_names"`   // project volume name -> docker volume name
	VolumeDriver map[string]string `json:"volume_drivers"` // project volume name -> driver
}

func (s *Store) Assignments(ctx context.Context, nodeID string) ([]Assignment, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.id,c.desired_state,c.docker_id,a.id,a.name,p.name,c.release,c.slot,r.spec,
		coalesce((SELECT json_object_agg(v.name, v.docker_name) FROM volumes v WHERE v.project_id=a.project_id),'{}'),
		coalesce((SELECT json_object_agg(v.name, v.driver) FROM volumes v WHERE v.project_id=a.project_id),'{}')
		FROM containers c JOIN apps a ON a.id=c.app_id JOIN projects p ON p.id=a.project_id
		JOIN releases r ON r.app_id=c.app_id AND r.version=c.release
		WHERE c.node_id=$1 ORDER BY c.created_at`, nodeID)
	if err != nil {
		return nil, err
	}
	var out []Assignment
	for rows.Next() {
		var as Assignment
		if err := rows.Scan(&as.ContainerID, &as.DesiredState, &as.DockerID, &as.AppID, &as.App, &as.Project, &as.Release, &as.Slot,
			&as.Spec, &as.VolumeNames, &as.VolumeDriver); err != nil {
			return nil, err
		}
		out = append(out, as)
	}
	return out, nil
}

// Endpoint is a routable backend for service discovery and ingress.
type Endpoint struct {
	App       string   `json:"app"`
	Project   string   `json:"project"`
	Domains   []string `json:"domains"`
	Port      int      `json:"port"`
	NodeAddr  string   `json:"node_addr"`
	HostPort  int      `json:"host_port"`
	IP        string   `json:"ip"`
	Container string   `json:"container"`
}

// Endpoints returns ready containers of the current release (falling back to
// any ready container during a roll-out, so traffic never drops to zero).
func (s *Store) Endpoints(ctx context.Context) ([]Endpoint, error) {
	rows, err := s.DB.Query(ctx, `SELECT a.name, p.name, r.spec->'domains', a.port, coalesce(n.address,''), c.host_port, c.ip, c.id
		FROM containers c JOIN apps a ON a.id=c.app_id JOIN projects p ON p.id=a.project_id
		JOIN releases r ON r.app_id=c.app_id AND r.version=c.release
		LEFT JOIN nodes n ON n.id=c.node_id
		WHERE c.desired_state='running' AND c.actual_state='running' AND c.health IN ('','healthy','none')
		  AND (n.status IS NULL OR n.status<>'down')
		ORDER BY p.name, a.name, c.slot`)
	if err != nil {
		return nil, err
	}
	var out []Endpoint
	for rows.Next() {
		var e Endpoint
		if err := rows.Scan(&e.App, &e.Project, &e.Domains, &e.Port, &e.NodeAddr, &e.HostPort, &e.IP, &e.Container); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// ---- volumes & snapshots -------------------------------------------------------------------

const volumeCols = `id,project_id,name,driver,docker_name,generation,node_id,size_mb,created_at`

func scanVolume(r interface{ Scan(...any) error }) (*Volume, error) {
	v := &Volume{}
	return v, r.Scan(&v.ID, &v.ProjectID, &v.Name, &v.Driver, &v.DockerName, &v.Generation, &v.NodeID, &v.SizeMB, &v.CreatedAt)
}

// DockerVolumeName is the Docker volume backing generation gen of v. It
// embeds part of the volume's unique id so a re-created project or a
// reinstalled cluster never adopts data left behind by an older volume
// with the same name.
func DockerVolumeName(projectName string, v *Volume, gen int) string {
	id := v.ID
	if i := strings.LastIndex(id, "_"); i >= 0 {
		id = id[i+1:]
	}
	if len(id) > 8 {
		id = id[:8]
	}
	return fmt.Sprintf("lit-%s-%s-%s-g%d", projectName, v.Name, id, gen)
}

func (s *Store) CreateVolume(ctx context.Context, v *Volume, projectName string) error {
	v.ID = NewID("vol")
	if v.Driver == "" {
		v.Driver = "local"
	}
	v.Generation = 1
	v.DockerName = DockerVolumeName(projectName, v, 1)
	return s.DB.QueryRow(ctx, `INSERT INTO volumes (id,project_id,name,driver,docker_name,size_mb) VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at`,
		v.ID, v.ProjectID, v.Name, v.Driver, v.DockerName, v.SizeMB).Scan(&v.CreatedAt)
}

func (s *Store) GetVolume(ctx context.Context, projectID, name string) (*Volume, error) {
	v, err := scanVolume(s.DB.QueryRow(ctx, `SELECT `+volumeCols+` FROM volumes WHERE project_id=$1 AND name=$2`, projectID, name))
	return v, notFound(err)
}

func (s *Store) GetVolumeByID(ctx context.Context, id string) (*Volume, error) {
	v, err := scanVolume(s.DB.QueryRow(ctx, `SELECT `+volumeCols+` FROM volumes WHERE id=$1`, id))
	return v, notFound(err)
}

func (s *Store) ListVolumes(ctx context.Context, projectID string) ([]Volume, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+volumeCols+` FROM volumes WHERE $1='' OR project_id=$1 ORDER BY name`, projectID)
	if err != nil {
		return nil, err
	}
	var out []Volume
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// PinVolume records the node a local volume lives on (first use wins).
func (s *Store) PinVolume(ctx context.Context, projectID, name, nodeID string) error {
	_, err := s.DB.Exec(ctx, `UPDATE volumes SET node_id=$3 WHERE project_id=$1 AND name=$2 AND node_id IS NULL AND driver='local'`, projectID, name, nodeID)
	return err
}

// NextGeneration points the volume at a fresh docker volume name and
// returns it (used by snapshot restore).
func (s *Store) NextGeneration(ctx context.Context, v *Volume, projectName string) error {
	v.Generation++
	v.DockerName = DockerVolumeName(projectName, v, v.Generation)
	_, err := s.DB.Exec(ctx, `UPDATE volumes SET generation=$2, docker_name=$3 WHERE id=$1`, v.ID, v.Generation, v.DockerName)
	return err
}

func (s *Store) DeleteVolume(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM volumes WHERE id=$1`, id)
	return err
}

func (s *Store) CreateSnapshot(ctx context.Context, sn *Snapshot) error {
	sn.ID = NewID("snap")
	sn.Status = "pending"
	if sn.Store == "" {
		sn.Store = "local"
	}
	return s.DB.QueryRow(ctx, `INSERT INTO snapshots (id,volume_id,docker_name,note,store) VALUES ($1,$2,$3,$4,$5) RETURNING created_at`,
		sn.ID, sn.VolumeID, sn.DockerName, sn.Note, sn.Store).Scan(&sn.CreatedAt)
}

func (s *Store) FinishSnapshot(ctx context.Context, id, status string, size int64, errMsg string) error {
	_, err := s.DB.Exec(ctx, `UPDATE snapshots SET status=$2, size_bytes=$3, error=$4 WHERE id=$1`, id, status, size, errMsg)
	return err
}

func (s *Store) ListSnapshots(ctx context.Context, volumeID string) ([]Snapshot, error) {
	rows, err := s.DB.Query(ctx, `SELECT id,volume_id,docker_name,status,size_bytes,note,error,store,created_at FROM snapshots WHERE volume_id=$1 ORDER BY created_at DESC`, volumeID)
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for rows.Next() {
		var sn Snapshot
		if err := rows.Scan(&sn.ID, &sn.VolumeID, &sn.DockerName, &sn.Status, &sn.SizeBytes, &sn.Note, &sn.Error, &sn.Store, &sn.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, nil
}

func (s *Store) DeleteSnapshot(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM snapshots WHERE id=$1`, id)
	return err
}

func (s *Store) GetSnapshot(ctx context.Context, id string) (*Snapshot, error) {
	sn := &Snapshot{}
	err := s.DB.QueryRow(ctx, `SELECT id,volume_id,docker_name,status,size_bytes,note,error,store,created_at FROM snapshots WHERE id=$1`, id).
		Scan(&sn.ID, &sn.VolumeID, &sn.DockerName, &sn.Status, &sn.SizeBytes, &sn.Note, &sn.Error, &sn.Store, &sn.CreatedAt)
	return sn, notFound(err)
}

// ---- builds -------------------------------------------------------------------------------------

func (s *Store) CreateBuild(ctx context.Context, b *Build) error {
	b.ID = NewID("bld")
	b.Status = "running"
	return s.DB.QueryRow(ctx, `INSERT INTO builds (id,app_id,source) VALUES ($1,$2,$3) RETURNING created_at`, b.ID, b.AppID, b.Source).Scan(&b.CreatedAt)
}

func (s *Store) FinishBuild(ctx context.Context, id, status, image, log string) error {
	_, err := s.DB.Exec(ctx, `UPDATE builds SET status=$2, image=$3, log=$4, finished_at=now() WHERE id=$1`, id, status, image, log)
	return err
}

func (s *Store) GetBuild(ctx context.Context, id string) (*Build, error) {
	b := &Build{}
	err := s.DB.QueryRow(ctx, `SELECT id,app_id,source,status,image,log,created_at,finished_at FROM builds WHERE id=$1`, id).
		Scan(&b.ID, &b.AppID, &b.Source, &b.Status, &b.Image, &b.Log, &b.CreatedAt, &b.FinishedAt)
	return b, notFound(err)
}

func (s *Store) ListBuilds(ctx context.Context, appID string) ([]Build, error) {
	rows, err := s.DB.Query(ctx, `SELECT id,app_id,source,status,image,created_at,finished_at FROM builds WHERE app_id=$1 ORDER BY created_at DESC LIMIT 50`, appID)
	if err != nil {
		return nil, err
	}
	var out []Build
	for rows.Next() {
		var b Build
		if err := rows.Scan(&b.ID, &b.AppID, &b.Source, &b.Status, &b.Image, &b.CreatedAt, &b.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// ---- events -------------------------------------------------------------------------------------

func (s *Store) AddEvent(ctx context.Context, e *Event) error {
	if e.Data == nil {
		e.Data = map[string]any{}
	}
	return s.DB.QueryRow(ctx, `INSERT INTO events (kind,project_id,subject,message,data) VALUES ($1,$2,$3,$4,$5) RETURNING id, at`,
		e.Kind, e.ProjectID, e.Subject, e.Message, e.Data).Scan(&e.ID, &e.At)
}

func (s *Store) ListEvents(ctx context.Context, projectIDs []string, all bool, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	ids, _ := json.Marshal(projectIDs)
	rows, err := s.DB.Query(ctx, `SELECT id,at,kind,project_id,subject,message,data FROM events
		WHERE $1 OR project_id IN (SELECT jsonb_array_elements_text($2::jsonb)) ORDER BY id DESC LIMIT $3`, all, string(ids), limit)
	if err != nil {
		return nil, err
	}
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.At, &e.Kind, &e.ProjectID, &e.Subject, &e.Message, &e.Data); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// PruneEvents keeps the event log bounded.
func (s *Store) PruneEvents(ctx context.Context, keep time.Duration) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM events WHERE at < now() - make_interval(secs => $1)`, keep.Seconds())
	return err
}

// ---- backup & restore -----------------------------------------------------------------------------

// backupTables are listed in foreign-key dependency order.
// Log lines and metric samples are history, not state, and are left out
// (restoring truncates them along with apps).
var backupTables = []string{"settings", "projects", "users", "tokens", "memberships", "nodes", "apps", "releases",
	"containers", "volumes", "snapshots", "builds", "events", "certs"}

// Backup exports every table as JSON.
func (s *Store) Backup(ctx context.Context) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	ver, err := s.SchemaVersion(ctx)
	if err != nil {
		return nil, err
	}
	out["_schema_version"] = json.RawMessage(fmt.Sprint(ver))
	for _, t := range backupTables {
		var raw json.RawMessage
		// table names come from the fixed list above, never from input
		if err := s.DB.QueryRow(ctx, `SELECT coalesce(json_agg(t),'[]') FROM `+t+` t`).Scan(&raw); err != nil {
			return nil, fmt.Errorf("%s: %w", t, err)
		}
		out[t] = raw
	}
	return out, nil
}

// Restore replaces all data with a backup taken at the same schema version.
func (s *Store) Restore(ctx context.Context, data map[string]json.RawMessage) error {
	ver, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if string(data["_schema_version"]) != fmt.Sprint(ver) {
		return fmt.Errorf("backup schema version %s does not match database version %d", data["_schema_version"], ver)
	}
	return s.DB.WithTx(ctx, func(tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, `TRUNCATE `+strings.Join(backupTables, ",")+` CASCADE`); err != nil {
			return err
		}
		for _, t := range backupTables {
			rows := data[t]
			if len(rows) == 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+t+` SELECT * FROM json_populate_recordset(null::`+t+`, $1::json)`, string(rows)); err != nil {
				return fmt.Errorf("%s: %w", t, err)
			}
		}
		_, err := tx.Exec(ctx, `SELECT setval('events_id_seq', coalesce((SELECT max(id) FROM events),0)+1, false)`)
		return err
	})
}
