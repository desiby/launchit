package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"strings"
	"time"
)

// NewID returns a short random id with a type prefix, e.g. "app_k3j9...".
func NewID(prefix string) string {
	b := make([]byte, 10)
	rand.Read(b)
	return prefix + "_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// NewSecret returns a random 32-byte hex secret.
func NewSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// HashToken is how API tokens are stored at rest.
func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

type Project struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	QuotaMaxApps       int       `json:"quota_max_apps"`
	QuotaMaxContainers int       `json:"quota_max_containers"`
	QuotaMaxMemoryMB   int       `json:"quota_max_memory_mb"`
	CreatedAt          time.Time `json:"created_at"`
	Role               string    `json:"role,omitempty"` // caller's role, when listed for a user
}

type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	IsAdmin   bool      `json:"is_admin"`
	CreatedAt time.Time `json:"created_at"`
}

type Member struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Role   string `json:"role"`
}

type Node struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Address       string            `json:"address"`
	AgentURL      string            `json:"agent_url"`
	SubnetIndex   int               `json:"subnet_index"`
	WGPublicKey   string            `json:"wg_public_key"`
	WGEndpoint    string            `json:"wg_endpoint"`
	CPUs          int               `json:"cpus"`
	MemoryMB      int               `json:"memory_mb"`
	Labels        map[string]string `json:"labels"`
	Status        string            `json:"status"`
	Version       string            `json:"version"`
	LastHeartbeat time.Time         `json:"last_heartbeat"`
	JoinedAt      time.Time         `json:"joined_at"`
	// computed
	Containers    int `json:"containers"`
	ReservedMemMB int `json:"reserved_memory_mb"`
}

type VolumeMount struct {
	Volume string `json:"volume"` // volume name within the project
	Path   string `json:"path"`
}

// AppSpec is the part of an app that defines how containers run. It is
// snapshotted into each release.
type AppSpec struct {
	Image      string            `json:"image"`
	Cmd        []string          `json:"cmd"`
	Env        map[string]string `json:"env"`
	Port       int               `json:"port"`
	CPUMillis  int               `json:"cpu_millis"`
	MemoryMB   int               `json:"memory_mb"`
	Domains    []string          `json:"domains"`
	HealthPath string            `json:"health_path"`
	Volumes    []VolumeMount     `json:"volumes"`
	Placement  map[string]string `json:"placement"`
}

type App struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	Name      string `json:"name"`
	AppSpec
	Replicas      int       `json:"replicas"`
	Strategy      string    `json:"strategy"`
	Release       int       `json:"release"`
	GitRepo       string    `json:"git_repo"`
	GitBranch     string    `json:"git_branch"`
	WebhookSecret string    `json:"webhook_secret,omitempty"`
	Previews      bool      `json:"previews"`
	ParentAppID   *string   `json:"parent_app_id"`
	Template      string    `json:"template"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// computed
	Running int    `json:"running"` // ready containers on the current release
	Serving int    `json:"serving"` // running containers on any release
	Status  string `json:"status"`
}

type Release struct {
	AppID       string    `json:"app_id"`
	Version     int       `json:"version"`
	Image       string    `json:"image"`
	Spec        AppSpec   `json:"spec"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

type Container struct {
	ID           string    `json:"id"`
	AppID        string    `json:"app_id"`
	Release      int       `json:"release"`
	NodeID       *string   `json:"node_id"`
	Slot         int       `json:"slot"`
	DesiredState string    `json:"desired_state"`
	ActualState  string    `json:"actual_state"`
	DockerID     string    `json:"docker_id"`
	IP           string    `json:"ip"`
	HostPort     int       `json:"host_port"`
	Health       string    `json:"health"`
	RestartCount int       `json:"restart_count"`
	Error        string    `json:"error"`
	CPUPercent   float64   `json:"cpu_percent"`
	MemBytes     int64     `json:"mem_bytes"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	// joined
	NodeName string `json:"node_name,omitempty"`
	AppName  string `json:"app_name,omitempty"`
}

// Ready means the container can receive traffic.
func (c *Container) Ready() bool {
	return c.ActualState == "running" && (c.Health == "" || c.Health == "healthy" || c.Health == "none")
}

type Volume struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	Name       string    `json:"name"`
	Driver     string    `json:"driver"`
	DockerName string    `json:"docker_name"`
	Generation int       `json:"generation"`
	NodeID     *string   `json:"node_id"`
	SizeMB     int       `json:"size_mb"`
	CreatedAt  time.Time `json:"created_at"`
}

type Snapshot struct {
	ID         string    `json:"id"`
	VolumeID   string    `json:"volume_id"`
	DockerName string    `json:"docker_name"`
	Status     string    `json:"status"`
	SizeBytes  int64     `json:"size_bytes"`
	Note       string    `json:"note"`
	Error      string    `json:"error"`
	Store      string    `json:"store"` // where the archive lives: local | s3
	CreatedAt  time.Time `json:"created_at"`
}

type Build struct {
	ID         string     `json:"id"`
	AppID      string     `json:"app_id"`
	Source     string     `json:"source"`
	Status     string     `json:"status"`
	Image      string     `json:"image"`
	Log        string     `json:"log,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type Event struct {
	ID        int64          `json:"id"`
	At        time.Time      `json:"at"`
	Kind      string         `json:"kind"`
	ProjectID *string        `json:"project_id"`
	Subject   string         `json:"subject"`
	Message   string         `json:"message"`
	Data      map[string]any `json:"data"`
}
