// Package templates is the catalogue behind one-click databases and app
// templates.
package templates

import (
	"fmt"
	"sort"

	"github.com/launchit/launchit/internal/store"
)

// Template describes a ready-made app.
type Template struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Category    string            `json:"category"` // database | app
	Image       string            `json:"image"`
	Port        int               `json:"port"`
	MemoryMB    int               `json:"memory_mb"`
	Env         map[string]string `json:"env"`
	Cmd         []string          `json:"cmd,omitempty"`
	DataPath    string            `json:"data_path,omitempty"` // gets a persistent volume
	// ConnFormat renders a connection string; %[1]s=host %[2]s=password %[3]d=port
	ConnFormat string `json:"-"`
}

// PasswordVar is substituted with a generated password.
const PasswordVar = "${PASSWORD}"

var catalog = map[string]Template{
	"postgres": {Name: "postgres", Category: "database", Description: "PostgreSQL 16", Image: "postgres:16-alpine", Port: 5432, MemoryMB: 512,
		Env:      map[string]string{"POSTGRES_USER": "app", "POSTGRES_DB": "app", "POSTGRES_PASSWORD": PasswordVar, "PGDATA": "/var/lib/postgresql/data/pgdata"},
		DataPath: "/var/lib/postgresql/data", ConnFormat: "postgres://app:%[2]s@%[1]s:%[3]d/app"},
	"mysql": {Name: "mysql", Category: "database", Description: "MySQL 8.4", Image: "mysql:8.4", Port: 3306, MemoryMB: 768,
		Env:      map[string]string{"MYSQL_ROOT_PASSWORD": PasswordVar, "MYSQL_DATABASE": "app"},
		DataPath: "/var/lib/mysql", ConnFormat: "mysql://root:%[2]s@%[1]s:%[3]d/app"},
	"mariadb": {Name: "mariadb", Category: "database", Description: "MariaDB 11", Image: "mariadb:11", Port: 3306, MemoryMB: 512,
		Env:      map[string]string{"MARIADB_ROOT_PASSWORD": PasswordVar, "MARIADB_DATABASE": "app"},
		DataPath: "/var/lib/mysql", ConnFormat: "mysql://root:%[2]s@%[1]s:%[3]d/app"},
	"redis": {Name: "redis", Category: "database", Description: "Redis 7 with AOF persistence", Image: "redis:7-alpine", Port: 6379, MemoryMB: 256,
		Cmd: []string{"redis-server", "--appendonly", "yes", "--requirepass", PasswordVar}, DataPath: "/data",
		ConnFormat: "redis://default:%[2]s@%[1]s:%[3]d/0"},
	"mongodb": {Name: "mongodb", Category: "database", Description: "MongoDB 7", Image: "mongo:7", Port: 27017, MemoryMB: 768,
		Env:      map[string]string{"MONGO_INITDB_ROOT_USERNAME": "app", "MONGO_INITDB_ROOT_PASSWORD": PasswordVar},
		DataPath: "/data/db", ConnFormat: "mongodb://app:%[2]s@%[1]s:%[3]d"},
	"minio": {Name: "minio", Category: "database", Description: "MinIO S3-compatible object storage", Image: "minio/minio:latest", Port: 9000, MemoryMB: 512,
		Env: map[string]string{"MINIO_ROOT_USER": "app", "MINIO_ROOT_PASSWORD": PasswordVar}, Cmd: []string{"server", "/data"},
		DataPath: "/data", ConnFormat: "http://app:%[2]s@%[1]s:%[3]d"},
	"nginx":  {Name: "nginx", Category: "app", Description: "NGINX static web server", Image: "nginx:alpine", Port: 80, MemoryMB: 64},
	"whoami": {Name: "whoami", Category: "app", Description: "Tiny HTTP echo service, handy for testing ingress", Image: "traefik/whoami:latest", Port: 80, MemoryMB: 32},
	"uptime-kuma": {Name: "uptime-kuma", Category: "app", Description: "Self-hosted uptime monitoring", Image: "louislam/uptime-kuma:1", Port: 3001, MemoryMB: 256,
		DataPath: "/app/data"},
}

func List() []Template {
	out := make([]Template, 0, len(catalog))
	for _, t := range catalog {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func Get(name string) (Template, bool) {
	t, ok := catalog[name]
	return t, ok
}

// Instantiate builds an app (and optional volume name) from a template.
func (t Template) Instantiate(appName, password string) (store.App, string) {
	sub := func(s string) string {
		if s == PasswordVar {
			return password
		}
		return s
	}
	a := store.App{Name: appName, Replicas: 1, Template: t.Name, Strategy: "rolling"}
	a.Image, a.Port, a.MemoryMB = t.Image, t.Port, t.MemoryMB
	a.Env = map[string]string{}
	for k, v := range t.Env {
		a.Env[k] = sub(v)
	}
	for _, c := range t.Cmd {
		a.Cmd = append(a.Cmd, sub(c))
	}
	vol := ""
	if t.DataPath != "" {
		vol = appName + "-data"
		a.Volumes = []store.VolumeMount{{Volume: vol, Path: t.DataPath}}
		a.Strategy = "recreate" // never run two writers on one data dir
	}
	return a, vol
}

// ConnectionString renders how other apps reach the instance.
func (t Template) ConnectionString(host, password string) string {
	if t.ConnFormat == "" {
		return fmt.Sprintf("http://%s:%d", host, t.Port)
	}
	return fmt.Sprintf(t.ConnFormat, host, password, t.Port)
}
