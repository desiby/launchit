package store

// migrations are applied in order and recorded in schema_migrations. Never
// edit a released migration; append a new one. This is the upgrade
// framework's schema half — the other half is the agent/server version
// handshake in the API.
var migrations = []string{
	// 1: core resources
	`
CREATE TABLE projects (
  id text PRIMARY KEY,
  name text NOT NULL UNIQUE,
  quota_max_apps int NOT NULL DEFAULT 0,
  quota_max_containers int NOT NULL DEFAULT 0,
  quota_max_memory_mb int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE users (
  id text PRIMARY KEY,
  email text NOT NULL UNIQUE,
  name text NOT NULL DEFAULT '',
  is_admin bool NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE tokens (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name text NOT NULL DEFAULT '',
  token_hash text NOT NULL UNIQUE,
  created_at timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz
);

CREATE TABLE memberships (
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role text NOT NULL CHECK (role IN ('owner','member','viewer')),
  PRIMARY KEY (project_id, user_id)
);

CREATE TABLE nodes (
  id text PRIMARY KEY,
  name text NOT NULL UNIQUE,
  address text NOT NULL DEFAULT '',
  agent_url text NOT NULL DEFAULT '',
  subnet_index int NOT NULL UNIQUE,
  wg_public_key text NOT NULL DEFAULT '',
  wg_endpoint text NOT NULL DEFAULT '',
  cpus int NOT NULL DEFAULT 0,
  memory_mb int NOT NULL DEFAULT 0,
  labels jsonb NOT NULL DEFAULT '{}',
  status text NOT NULL DEFAULT 'ready' CHECK (status IN ('ready','down','draining')),
  version text NOT NULL DEFAULT '',
  last_heartbeat timestamptz NOT NULL DEFAULT now(),
  joined_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE apps (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  image text NOT NULL DEFAULT '',
  cmd jsonb NOT NULL DEFAULT '[]',
  env jsonb NOT NULL DEFAULT '{}',
  port int NOT NULL DEFAULT 0,
  replicas int NOT NULL DEFAULT 1,
  cpu_millis int NOT NULL DEFAULT 0,
  memory_mb int NOT NULL DEFAULT 256,
  domains jsonb NOT NULL DEFAULT '[]',
  health_path text NOT NULL DEFAULT '',
  volumes jsonb NOT NULL DEFAULT '[]',
  placement jsonb NOT NULL DEFAULT '{}',
  strategy text NOT NULL DEFAULT 'rolling' CHECK (strategy IN ('rolling','recreate')),
  release int NOT NULL DEFAULT 0,
  git_repo text NOT NULL DEFAULT '',
  git_branch text NOT NULL DEFAULT '',
  webhook_secret text NOT NULL DEFAULT '',
  previews bool NOT NULL DEFAULT false,
  parent_app_id text REFERENCES apps(id) ON DELETE CASCADE,
  template text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name)
);

-- An immutable snapshot of an app's runtime spec. Rollback = point
-- apps.release at an older row and let the reconciler roll.
CREATE TABLE releases (
  app_id text NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  version int NOT NULL,
  image text NOT NULL,
  spec jsonb NOT NULL,
  description text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (app_id, version)
);

CREATE TABLE containers (
  id text PRIMARY KEY,
  app_id text NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  release int NOT NULL,
  node_id text REFERENCES nodes(id) ON DELETE SET NULL,
  slot int NOT NULL,
  desired_state text NOT NULL DEFAULT 'running' CHECK (desired_state IN ('running','removed')),
  actual_state text NOT NULL DEFAULT 'pending',
  docker_id text NOT NULL DEFAULT '',
  ip text NOT NULL DEFAULT '',
  host_port int NOT NULL DEFAULT 0,
  health text NOT NULL DEFAULT '',
  restart_count int NOT NULL DEFAULT 0,
  error text NOT NULL DEFAULT '',
  cpu_percent float8 NOT NULL DEFAULT 0,
  mem_bytes bigint NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX containers_app ON containers(app_id);
CREATE INDEX containers_node ON containers(node_id);

CREATE TABLE volumes (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  driver text NOT NULL DEFAULT 'local',
  docker_name text NOT NULL,
  generation int NOT NULL DEFAULT 1,
  node_id text REFERENCES nodes(id) ON DELETE SET NULL,
  size_mb int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name)
);

CREATE TABLE snapshots (
  id text PRIMARY KEY,
  volume_id text NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
  docker_name text NOT NULL,
  status text NOT NULL DEFAULT 'pending',
  size_bytes bigint NOT NULL DEFAULT 0,
  note text NOT NULL DEFAULT '',
  error text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE builds (
  id text PRIMARY KEY,
  app_id text NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  source text NOT NULL DEFAULT '',
  status text NOT NULL DEFAULT 'running',
  image text NOT NULL DEFAULT '',
  log text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz
);

CREATE TABLE events (
  id bigserial PRIMARY KEY,
  at timestamptz NOT NULL DEFAULT now(),
  kind text NOT NULL,
  project_id text,
  subject text NOT NULL DEFAULT '',
  message text NOT NULL DEFAULT '',
  data jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX events_at ON events(at DESC);
`,
	// 2: cluster settings (join token, WireGuard network, etc.)
	`
CREATE TABLE settings (
  key text PRIMARY KEY,
  value text NOT NULL
);
`,
	// 3: log & metric history, shared ACME certificate cache, snapshot backends
	`
CREATE TABLE log_lines (
  id bigserial PRIMARY KEY,
  at timestamptz NOT NULL,
  app_id text NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  container_id text NOT NULL,
  slot int NOT NULL,
  release int NOT NULL,
  node text NOT NULL,
  line text NOT NULL
);
CREATE INDEX log_lines_app_at ON log_lines(app_id, at);
CREATE INDEX log_lines_node_container ON log_lines(node, container_id, at);

CREATE TABLE metric_samples (
  at timestamptz NOT NULL,
  app_id text NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  running int NOT NULL,
  cpu_percent float8 NOT NULL,
  mem_bytes bigint NOT NULL,
  PRIMARY KEY (app_id, at)
);

CREATE TABLE certs (
  key text PRIMARY KEY,
  data bytea NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE snapshots ADD COLUMN store text NOT NULL DEFAULT 'local';
`,
}
