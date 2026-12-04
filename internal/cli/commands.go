package cli

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/launchit/launchit/internal/builder"
	"github.com/launchit/launchit/internal/store"
	"github.com/launchit/launchit/internal/templates"
	"github.com/launchit/launchit/internal/version"
	"github.com/spf13/cobra"
)

// Main runs the launchit command line.
func Main(args []string) {
	root := rootCommand()
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// cmdSpec describes one command. Leaf commands keep their own flag parsing
// (parse() in flags.go) so flags may appear anywhere, as before; Cobra
// provides the command tree, help, suggestions and shell completion.
type cmdSpec struct {
	use, short string
	aliases    []string
	group      string
	run        func([]string)
}

func rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:          "launchit",
		Short:        "A self-hosted, Docker-native cloud",
		Long:         "launchit runs a self-hosted, Docker-native cloud: control plane, node agent, ingress and CLI in one binary.\n\nMost commands take -p/--project NAME (default from config). Run 'launchit COMMAND -h' for a command's flags.",
		Version:      version.Version,
		SilenceUsage: true,
	}
	root.AddGroup(&cobra.Group{ID: "run", Title: "Run the platform:"}, &cobra.Group{ID: "apps", Title: "Apps:"},
		&cobra.Group{ID: "data", Title: "Storage & services:"}, &cobra.Group{ID: "cluster", Title: "Cluster & access:"})
	specs := []cmdSpec{
		{"up", "All-in-one single node: server + agent + ingress (+ PostgreSQL)", nil, "run", runUp},
		{"server", "Run the control plane (API, scheduler, reconciler, event bus)", nil, "run", runServer},
		{"agent", "Run a node agent and join this machine to a cluster", nil, "run", runAgent},
		{"ingress", "Run the built-in HTTP router", nil, "run", runIngress},
		{"migrate", "Apply database migrations", nil, "run", runMigrate},

		{"apps [create|info|update|rm] [NAME]", "List and manage apps", []string{"app"}, "apps", cmdApps},
		{"deploy [APP]", "Build the current directory (or --image) and release it", nil, "apps", cmdDeploy},
		{"scale APP N", "Set the replica count", nil, "apps", cmdScale},
		{"restart APP", "Rolling restart", nil, "apps", cmdRestart},
		{"ps [APP]", "List containers", nil, "apps", cmdPs},
		{"logs APP", "Show merged logs of all replicas (-f to follow, --since/--grep for history)", nil, "apps", cmdLogs},
		{"stats APP", "CPU and memory per container (--history for trends)", nil, "apps", cmdStats},
		{"env APP [set K=V...|unset K...]", "Show or change environment variables", nil, "apps", cmdEnv},
		{"releases APP", "List releases", nil, "apps", cmdReleases},
		{"rollback APP [VERSION]", "Roll back to a previous release", nil, "apps", cmdRollback},
		{"git connect APP REPO", "Deploy from a git repository (push-to-deploy, previews)", nil, "apps", cmdGit},
		{"previews APP", "List preview environments", nil, "apps", cmdPreviews},
		{"builds APP [BUILD]", "List builds or show a build log", nil, "apps", cmdBuilds},

		{"volumes [create|rm] [NAME]", "List and manage persistent volumes", []string{"volume"}, "data", cmdVolumes},
		{"snapshots VOLUME [create|restore ID|rm ID]", "List, take, restore and delete volume snapshots", []string{"snapshot"}, "data", cmdSnapshots},
		{"templates", "List one-click databases and app templates", nil, "data", cmdTemplates},
		{"db create TYPE [NAME]", "Create a database or app from a template", nil, "data", cmdDB},

		{"login", "Save server URL and API token", nil, "cluster", cmdLogin},
		{"whoami", "Show the current user", nil, "cluster", cmdWhoami},
		{"token [NAME]", "Create an API token for yourself", nil, "cluster", cmdToken},
		{"projects [create|rm|use|quota|members|add-member|rm-member]", "List and manage projects", []string{"project"}, "cluster", cmdProjects},
		{"users [create EMAIL]", "List or create users (admin)", nil, "cluster", cmdUsers},
		{"nodes [drain|activate|rm NODE]", "List and manage nodes", []string{"node"}, "cluster", cmdNodes},
		{"cluster", "Show cluster settings and the node join command (admin)", nil, "cluster", cmdCluster},
		{"events", "Show the event log (-f to follow)", nil, "cluster", cmdEvents},
		{"admin backup|restore", "Back up or restore control-plane state (admin)", nil, "cluster", cmdAdmin},
	}
	for _, sp := range specs {
		sp := sp
		root.AddCommand(&cobra.Command{
			Use:                sp.use,
			Short:              sp.short,
			Aliases:            sp.aliases,
			GroupID:            sp.group,
			DisableFlagParsing: true, // each command parses its own flags
			Run:                func(cmd *cobra.Command, args []string) { sp.run(args) },
		})
	}
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Run:   func(*cobra.Command, []string) { fmt.Println("launchit", version.Version) },
	})
	return root
}

// common flag set with --project / -p
func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	p := fs.String("project", "", "project")
	fs.StringVar(p, "p", "", "project (shorthand)")
	return fs, p
}

func need(pos []string, n int, use string) {
	if len(pos) < n {
		fatal("usage: launchit %s", use)
	}
}

func cmdLogin(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", "", "control-plane URL")
	token := fs.String("token", "", "API token")
	project := fs.String("project", "default", "default project")
	parse(fs, args)
	if *server == "" || *token == "" {
		fatal("usage: launchit login --server URL --token TOKEN")
	}
	c := &clientConfig{Server: *server, Token: *token, Project: *project}
	cl := &client{cfg: c, hc: newClientHTTP()}
	var u store.User
	cl.do("GET", "/v1/me", nil, &u)
	if err := c.save(); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("logged in to %s as %s (config: %s)\n", *server, u.Email, configPath())
}

func cmdWhoami(args []string) {
	c := newClient()
	var u store.User
	c.do("GET", "/v1/me", nil, &u)
	role := "user"
	if u.IsAdmin {
		role = "admin"
	}
	fmt.Printf("%s (%s) on %s, project %s\n", u.Email, role, c.cfg.Server, c.cfg.Project)
}

func cmdToken(args []string) {
	c := newClient()
	name := "cli"
	if len(args) > 0 {
		name = args[0]
	}
	var out map[string]string
	c.do("POST", "/v1/tokens", map[string]string{"name": name}, &out)
	fmt.Println(out["token"])
}

// ---- projects --------------------------------------------------------------------------

func cmdProjects(args []string) {
	fs := flag.NewFlagSet("projects", flag.ExitOnError)
	apps := fs.Int("apps", 0, "max apps (0 = unlimited)")
	ctrs := fs.Int("containers", 0, "max containers")
	mem := fs.Int("memory", 0, "max memory MB")
	force := fs.Bool("force", false, "delete even if apps exist")
	pos := parse(fs, args)
	c := newClient()
	sub := "ls"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "ls", "list":
		var ps []store.Project
		c.do("GET", "/v1/projects", nil, &ps)
		var rows [][]string
		for _, p := range ps {
			cur := ""
			if p.Name == c.cfg.Project {
				cur = "*"
			}
			q := "-"
			if p.QuotaMaxApps+p.QuotaMaxContainers+p.QuotaMaxMemoryMB > 0 {
				q = fmt.Sprintf("apps=%d ctrs=%d mem=%dMB", p.QuotaMaxApps, p.QuotaMaxContainers, p.QuotaMaxMemoryMB)
			}
			rows = append(rows, []string{cur + p.Name, p.Role, q, ago(p.CreatedAt)})
		}
		table("NAME\tROLE\tQUOTAS\tCREATED", rows)
	case "create":
		need(pos, 2, "projects create NAME")
		var p store.Project
		c.do("POST", "/v1/projects", map[string]string{"name": pos[1]}, &p)
		fmt.Printf("created project %s\n", p.Name)
	case "rm", "delete":
		need(pos, 2, "projects rm NAME [--force]")
		q := ""
		if *force {
			q = "?force=true"
		}
		c.do("DELETE", c.projectPath(pos[1])+q, nil, nil)
		fmt.Printf("deleted project %s\n", pos[1])
	case "use":
		need(pos, 2, "projects use NAME")
		c.do("GET", c.projectPath(pos[1])+"/usage", nil, nil)
		c.cfg.Project = pos[1]
		c.cfg.save()
		fmt.Printf("now using project %s\n", pos[1])
	case "quota":
		need(pos, 2, "projects quota NAME [--apps N --containers N --memory MB]")
		if *apps+*ctrs+*mem > 0 {
			c.do("PUT", c.projectPath(pos[1])+"/quotas", map[string]int{"max_apps": *apps, "max_containers": *ctrs, "max_memory_mb": *mem}, nil)
		}
		var u map[string]map[string]int
		c.do("GET", c.projectPath(pos[1])+"/usage", nil, &u)
		fmt.Printf("apps        %d / %s\ncontainers  %d / %s\nmemory MB   %d / %s\n",
			u["usage"]["apps"], lim(u["quotas"]["max_apps"]), u["usage"]["containers"], lim(u["quotas"]["max_containers"]),
			u["usage"]["memory_mb"], lim(u["quotas"]["max_memory_mb"]))
	case "members":
		need(pos, 2, "projects members NAME")
		var ms []store.Member
		c.do("GET", c.projectPath(pos[1])+"/members", nil, &ms)
		var rows [][]string
		for _, m := range ms {
			rows = append(rows, []string{m.Email, m.Role})
		}
		table("EMAIL\tROLE", rows)
	case "add-member":
		need(pos, 4, "projects add-member PROJECT EMAIL owner|member|viewer")
		c.do("PUT", c.projectPath(pos[1])+"/members", map[string]string{"email": pos[2], "role": pos[3]}, nil)
		fmt.Printf("%s is now %s of %s\n", pos[2], pos[3], pos[1])
	case "rm-member":
		need(pos, 3, "projects rm-member PROJECT EMAIL")
		c.do("DELETE", c.projectPath(pos[1])+"/members/"+url.PathEscape(pos[2]), nil, nil)
		fmt.Printf("removed %s from %s\n", pos[2], pos[1])
	default:
		fatal("unknown projects subcommand %q", sub)
	}
}

func lim(n int) string {
	if n == 0 {
		return "unlimited"
	}
	return strconv.Itoa(n)
}

// ---- apps -------------------------------------------------------------------------------

type appFlags struct {
	image, cmd, health, strategy, placement *string
	port, replicas, memory, cpu             *int
	env, domain, volume, label              multi
	noDeploy                                *bool
	fs                                      *flag.FlagSet
}

func newAppFlags(fs *flag.FlagSet) *appFlags {
	f := &appFlags{fs: fs}
	f.image = fs.String("image", "", "container image")
	f.cmd = fs.String("cmd", "", "command override (space separated)")
	f.health = fs.String("health", "", "HTTP health check path, e.g. /healthz")
	f.strategy = fs.String("strategy", "", "rolling|recreate")
	f.port = fs.Int("port", -1, "port the app listens on")
	f.replicas = fs.Int("replicas", -1, "replica count")
	f.memory = fs.Int("memory", -1, "memory MB per replica")
	f.cpu = fs.Int("cpu", -1, "CPU millicores per replica (1000 = 1 core)")
	fs.Var(&f.env, "env", "KEY=VALUE (repeatable)")
	fs.Var(&f.domain, "domain", "public domain (repeatable)")
	fs.Var(&f.volume, "volume", "VOLUME:/path (repeatable)")
	fs.Var(&f.label, "place", "node label constraint key=value (repeatable)")
	f.noDeploy = fs.Bool("no-deploy", false, "save without releasing")
	return f
}

func (f *appFlags) body(name string) map[string]any {
	b := map[string]any{}
	if name != "" {
		b["name"] = name
	}
	set := map[string]bool{}
	f.fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	if set["image"] {
		b["image"] = *f.image
	}
	if set["cmd"] {
		b["cmd"] = strings.Fields(*f.cmd)
	}
	if set["health"] {
		b["health_path"] = *f.health
	}
	if set["strategy"] {
		b["strategy"] = *f.strategy
	}
	if *f.port >= 0 {
		b["port"] = *f.port
	}
	if *f.replicas >= 0 {
		b["replicas"] = *f.replicas
	}
	if *f.memory >= 0 {
		b["memory_mb"] = *f.memory
	}
	if *f.cpu >= 0 {
		b["cpu_millis"] = *f.cpu
	}
	if len(f.env) > 0 {
		b["env"] = kv(f.env)
	}
	if set["domain"] {
		b["domains"] = []string(f.domain)
	}
	if set["volume"] {
		var vs []store.VolumeMount
		for _, v := range f.volume {
			name, path, ok := strings.Cut(v, ":")
			if !ok {
				fatal("--volume expects NAME:/path")
			}
			vs = append(vs, store.VolumeMount{Volume: name, Path: path})
		}
		b["volumes"] = vs
	}
	if set["place"] {
		b["placement"] = kv(f.label)
	}
	if *f.noDeploy {
		b["no_deploy"] = true
	}
	return b
}

func cmdApps(args []string) {
	fs, project := flags("apps")
	af := newAppFlags(fs)
	jsonOut := fs.Bool("json", false, "JSON output")
	pos := parse(fs, args)
	c := newClient()
	pp := c.projectPath(*project)
	sub := "ls"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "ls", "list":
		var apps []store.App
		c.do("GET", pp+"/apps", nil, &apps)
		if *jsonOut {
			printJSON(apps)
			return
		}
		var rows [][]string
		for _, a := range apps {
			img := a.Image
			if len(img) > 40 {
				img = "…" + img[len(img)-39:]
			}
			rows = append(rows, []string{a.Name, a.Status, fmt.Sprintf("%d/%d", a.Running, a.Replicas), fmt.Sprintf("v%d", a.Release), img, strings.Join(a.Domains, ",")})
		}
		table("NAME\tSTATUS\tREADY\tRELEASE\tIMAGE\tDOMAINS", rows)
	case "create":
		need(pos, 2, "apps create NAME --image IMG [--port N --replicas N --env K=V --domain D --volume V:/path ...]")
		var a store.App
		c.do("POST", pp+"/apps", af.body(pos[1]), &a)
		fmt.Printf("created %s", a.Name)
		if a.Release > 0 {
			fmt.Printf(" and released v%d — watch it with `launchit ps %s`", a.Release, a.Name)
		}
		fmt.Println()
	case "info", "show":
		need(pos, 2, "apps info NAME")
		var out struct {
			App        store.App         `json:"app"`
			Containers []store.Container `json:"containers"`
		}
		c.do("GET", pp+"/apps/"+pos[1], nil, &out)
		if *jsonOut {
			printJSON(out)
			return
		}
		a := out.App
		fmt.Printf("%s/%s  %s  release v%d  (%d/%d ready)\n", a.Project, a.Name, a.Status, a.Release, a.Running, a.Replicas)
		fmt.Printf("  image     %s\n  port      %d\n  memory    %dMB  cpu %dm\n  strategy  %s\n", a.Image, a.Port, a.MemoryMB, a.CPUMillis, a.Strategy)
		if len(a.Domains) > 0 {
			fmt.Printf("  domains   %s\n", strings.Join(a.Domains, ", "))
		}
		fmt.Printf("  internal  %s.%s.internal\n", a.Name, a.Project)
		if a.HealthPath != "" {
			fmt.Printf("  health    %s\n", a.HealthPath)
		}
		for _, v := range a.Volumes {
			fmt.Printf("  volume    %s -> %s\n", v.Volume, v.Path)
		}
		if a.GitRepo != "" {
			fmt.Printf("  git       %s@%s (previews: %v)\n", a.GitRepo, a.GitBranch, a.Previews)
		}
		keys := make([]string, 0, len(a.Env))
		for k := range a.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			fmt.Printf("  env       %s\n", strings.Join(keys, ", "))
		}
		fmt.Println()
		printContainers(out.Containers)
	case "update":
		need(pos, 2, "apps update NAME [flags]")
		var a store.App
		c.do("PATCH", pp+"/apps/"+pos[1], af.body(""), &a)
		fmt.Printf("updated %s (release v%d)\n", a.Name, a.Release)
	case "rm", "delete", "destroy":
		need(pos, 2, "apps rm NAME")
		c.do("DELETE", pp+"/apps/"+pos[1], nil, nil)
		fmt.Printf("deleted %s\n", pos[1])
	default:
		fatal("unknown apps subcommand %q", sub)
	}
}

func printContainers(cs []store.Container) {
	var rows [][]string
	for _, c := range cs {
		state := c.ActualState
		if c.DesiredState == "removed" {
			state += " (stopping)"
		}
		port := "-"
		if c.HostPort > 0 {
			port = strconv.Itoa(c.HostPort)
		}
		errs := c.Error
		if len(errs) > 60 {
			errs = errs[:60] + "…"
		}
		rows = append(rows, []string{c.AppName + "." + strconv.Itoa(c.Slot), fmt.Sprintf("v%d", c.Release), c.NodeName, state, c.Health, c.IP, port,
			fmt.Sprintf("%.1f%%", c.CPUPercent), bytesHuman(c.MemBytes), strconv.Itoa(c.RestartCount), errs})
	}
	table("CONTAINER\tREL\tNODE\tSTATE\tHEALTH\tIP\tHOSTPORT\tCPU\tMEM\tRESTARTS\tERROR", rows)
}

func cmdPs(args []string) {
	fs, project := flags("ps")
	pos := parse(fs, args)
	c := newClient()
	if len(pos) == 0 {
		var apps []store.App
		c.do("GET", c.projectPath(*project)+"/apps", nil, &apps)
		var all []store.Container
		for _, a := range apps {
			var cs []store.Container
			c.do("GET", c.projectPath(*project)+"/apps/"+a.Name+"/containers", nil, &cs)
			all = append(all, cs...)
		}
		printContainers(all)
		return
	}
	var cs []store.Container
	c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/containers", nil, &cs)
	printContainers(cs)
}

func cmdScale(args []string) {
	fs, project := flags("scale")
	pos := parse(fs, args)
	need(pos, 2, "scale APP N")
	n, err := strconv.Atoi(pos[1])
	if err != nil {
		fatal("replicas must be a number")
	}
	c := newClient()
	c.do("POST", c.projectPath(*project)+"/apps/"+pos[0]+"/scale", map[string]int{"replicas": n}, nil)
	fmt.Printf("scaling %s to %d\n", pos[0], n)
}

func cmdRestart(args []string) {
	fs, project := flags("restart")
	pos := parse(fs, args)
	need(pos, 1, "restart APP")
	c := newClient()
	var r store.Release
	c.do("POST", c.projectPath(*project)+"/apps/"+pos[0]+"/restart", nil, &r)
	fmt.Printf("rolling restart of %s (v%d)\n", pos[0], r.Version)
}

func cmdLogs(args []string) {
	fs, project := flags("logs")
	follow := fs.Bool("f", false, "follow")
	fs.BoolVar(follow, "follow", false, "follow")
	tail := fs.String("tail", "", "lines (live: per container, default 100; history: total, default 5000)")
	ts := fs.Bool("timestamps", false, "show timestamps")
	since := fs.String("since", "", "stored history from this far back, e.g. 30m, 6h, 2d, or an RFC 3339 time")
	until := fs.String("until", "", "stored history up to this time (same formats as --since)")
	grep := fs.String("grep", "", "only stored lines containing this text (case-insensitive)")
	pos := parse(fs, args)
	need(pos, 1, "logs APP [-f] [--tail N] [--since 1h] [--until 10m] [--grep TEXT]")
	c := newClient()
	q := url.Values{"follow": {strconv.FormatBool(*follow)}, "timestamps": {strconv.FormatBool(*ts)}}
	if *tail != "" {
		q.Set("tail", *tail)
	}
	if *since != "" || *until != "" || *grep != "" {
		if *follow {
			fatal("-f cannot be combined with --since/--until/--grep")
		}
		q.Set("since", *since)
		q.Set("until", *until)
		q.Set("grep", *grep)
	}
	resp := c.req("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/logs?"+q.Encode(), nil, "")
	defer resp.Body.Close()
	io.Copy(os.Stdout, resp.Body)
}

func cmdStats(args []string) {
	fs, project := flags("stats")
	history := fs.String("history", "", "show stored history, e.g. 1h, 6h, 7d")
	pos := parse(fs, args)
	need(pos, 1, "stats APP [--history 6h]")
	c := newClient()
	if *history != "" {
		var out struct {
			Points []struct {
				At         time.Time `json:"at"`
				Running    float64   `json:"running"`
				CPUPercent float64   `json:"cpu_percent"`
				MemBytes   float64   `json:"mem_bytes"`
			} `json:"points"`
		}
		c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/metrics?since="+url.QueryEscape(*history), nil, &out)
		if len(out.Points) == 0 {
			fmt.Println("no samples yet (one is recorded every minute)")
			return
		}
		var cpu, mem []float64
		for _, p := range out.Points {
			cpu = append(cpu, p.CPUPercent)
			mem = append(mem, p.MemBytes)
		}
		fmt.Printf("%s over the last %s (%d points)\n", pos[0], *history, len(out.Points))
		fmt.Printf("  CPU %%   %s  max %.2f%%\n", sparkline(cpu), maxOf(cpu))
		fmt.Printf("  memory  %s  max %s\n\n", sparkline(mem), bytesHuman(int64(maxOf(mem))))
		step := 1
		if len(out.Points) > 24 {
			step = len(out.Points) / 24
		}
		var rows [][]string
		for i := 0; i < len(out.Points); i += step {
			p := out.Points[i]
			rows = append(rows, []string{p.At.Local().Format("01-02 15:04"), fmt.Sprintf("%.1f", p.Running), fmt.Sprintf("%.2f%%", p.CPUPercent), bytesHuman(int64(p.MemBytes))})
		}
		table("TIME\tRUNNING\tCPU\tMEMORY", rows)
		return
	}
	var out struct {
		Containers []struct {
			Container string  `json:"container"`
			Slot      int     `json:"slot"`
			Node      string  `json:"node"`
			State     string  `json:"state"`
			CPU       float64 `json:"cpu_percent"`
			MemMB     float64 `json:"mem_mb"`
		} `json:"containers"`
		CPU float64 `json:"total_cpu_percent"`
		Mem float64 `json:"total_mem_mb"`
	}
	c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/stats", nil, &out)
	var rows [][]string
	for _, r := range out.Containers {
		rows = append(rows, []string{fmt.Sprintf("%s.%d", pos[0], r.Slot), r.Node, r.State, fmt.Sprintf("%.2f%%", r.CPU), fmt.Sprintf("%.1f MB", r.MemMB)})
	}
	rows = append(rows, []string{"TOTAL", "", "", fmt.Sprintf("%.2f%%", out.CPU), fmt.Sprintf("%.1f MB", out.Mem)})
	table("CONTAINER\tNODE\tSTATE\tCPU\tMEMORY", rows)
}

func cmdEnv(args []string) {
	fs, project := flags("env")
	pos := parse(fs, args)
	need(pos, 1, "env APP [set K=V ... | unset K ...]")
	c := newClient()
	path := c.projectPath(*project) + "/apps/" + pos[0]
	if len(pos) == 1 {
		var out struct {
			App store.App `json:"app"`
		}
		c.do("GET", path, nil, &out)
		keys := make([]string, 0, len(out.App.Env))
		for k := range out.App.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("%s=%s\n", k, out.App.Env[k])
		}
		return
	}
	env := map[string]*string{}
	switch pos[1] {
	case "set":
		for k, v := range kv(pos[2:]) {
			v := v
			env[k] = &v
		}
	case "unset":
		for _, k := range pos[2:] {
			env[k] = nil
		}
	default:
		fatal("usage: launchit env APP [set K=V ... | unset K ...]")
	}
	var a store.App
	c.do("PATCH", path, map[string]any{"env": env}, &a)
	fmt.Printf("updated env of %s; released v%d\n", a.Name, a.Release)
}

func cmdReleases(args []string) {
	fs, project := flags("releases")
	pos := parse(fs, args)
	need(pos, 1, "releases APP")
	c := newClient()
	var rs []store.Release
	c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/releases", nil, &rs)
	var rows [][]string
	for _, r := range rs {
		rows = append(rows, []string{fmt.Sprintf("v%d", r.Version), r.Image, r.Description, ago(r.CreatedAt)})
	}
	table("VERSION\tIMAGE\tDESCRIPTION\tCREATED", rows)
}

func cmdRollback(args []string) {
	fs, project := flags("rollback")
	pos := parse(fs, args)
	need(pos, 1, "rollback APP [VERSION]")
	v := 0
	if len(pos) > 1 {
		v, _ = strconv.Atoi(strings.TrimPrefix(pos[1], "v"))
	}
	c := newClient()
	var r store.Release
	c.do("POST", c.projectPath(*project)+"/apps/"+pos[0]+"/rollback", map[string]int{"version": v}, &r)
	fmt.Printf("%s: %s (now v%d)\n", pos[0], r.Description, r.Version)
}

// cmdDeploy builds the current directory (or --dir) on the control plane,
// or releases a prebuilt --image.
func cmdDeploy(args []string) {
	fs, project := flags("deploy")
	image := fs.String("image", "", "deploy a prebuilt image instead of building")
	dir := fs.String("dir", ".", "source directory with a Dockerfile")
	dockerfile := fs.String("dockerfile", "", "Dockerfile path within the context")
	create := fs.Bool("create", true, "create the app if it does not exist")
	port := fs.Int("port", 0, "port (when creating)")
	pos := parse(fs, args)
	c := newClient()
	app := ""
	if len(pos) > 0 {
		app = pos[0]
	} else {
		abs, _ := filepath.Abs(*dir)
		app = sanitizeName(filepath.Base(abs))
	}
	pp := c.projectPath(*project)
	if *create {
		var apps []store.App
		c.do("GET", pp+"/apps", nil, &apps)
		found := false
		for _, a := range apps {
			found = found || a.Name == app
		}
		if !found {
			body := map[string]any{"name": app, "no_deploy": *image == ""}
			if *image != "" {
				body["image"] = *image
			}
			if *port > 0 {
				body["port"] = *port
			}
			c.do("POST", pp+"/apps", body, nil)
			fmt.Printf("created app %s\n", app)
			if *image != "" {
				return
			}
		}
	}
	if *image != "" {
		var r store.Release
		c.do("POST", pp+"/apps/"+app+"/deploy", map[string]string{"image": *image}, &r)
		fmt.Printf("released %s v%d (%s)\n", app, r.Version, *image)
		return
	}
	if !builder.HasDockerfile(*dir, *dockerfile) {
		fatal("no Dockerfile in %s (use --image to deploy a prebuilt image)", *dir)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(builder.TarDir(*dir, pw)) }()
	q := url.Values{"source": {"cli upload from " + hostname()}}
	if *dockerfile != "" {
		q.Set("dockerfile", *dockerfile)
	}
	resp := c.req("POST", pp+"/apps/"+app+"/builds?"+q.Encode(), pr, "application/x-tar")
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	failed := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "ERROR:") {
			failed = true
		}
		fmt.Println(line)
	}
	if failed {
		os.Exit(1)
	}
}

func sparkline(v []float64) string {
	const bars = "▁▂▃▄▅▆▇█"
	r := []rune(bars)
	if len(v) > 60 {
		// downsample by averaging into 60 buckets
		out := make([]float64, 60)
		for i := range out {
			lo, hi := i*len(v)/60, (i+1)*len(v)/60
			sum := 0.0
			for _, x := range v[lo:hi] {
				sum += x
			}
			out[i] = sum / float64(hi-lo)
		}
		v = out
	}
	mx := maxOf(v)
	var b strings.Builder
	for _, x := range v {
		i := 0
		if mx > 0 {
			i = int(x / mx * float64(len(r)-1))
		}
		b.WriteRune(r[i])
	}
	return b.String()
}

func maxOf(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		if x > m {
			m = x
		}
	}
	return m
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

func cmdGit(args []string) {
	fs, project := flags("git")
	branch := fs.String("branch", "main", "production branch")
	previews := fs.Bool("previews", false, "create preview environments for other branches")
	pos := parse(fs, args)
	need(pos, 3, "git connect APP REPO [--branch main] [--previews]")
	if pos[0] != "connect" && pos[0] != "deploy" {
		fatal("usage: launchit git connect APP REPO [--branch main] [--previews]")
	}
	c := newClient()
	var out map[string]any
	c.do("POST", c.projectPath(*project)+"/apps/"+pos[1]+"/git", map[string]any{"repo": pos[2], "branch": *branch, "previews": *previews}, &out)
	fmt.Printf("building %s@%s for %s (follow with `launchit builds %s`)\n\n", pos[2], *branch, pos[1], pos[1])
	fmt.Printf("For push-to-deploy, add a webhook to your repository:\n  URL:     %s%v\n  Secret:  %v\n  Content: application/json, push events\n",
		strings.TrimRight(c.cfg.Server, "/"), out["webhook_url"], out["webhook_secret"])
}

func cmdPreviews(args []string) {
	fs, project := flags("previews")
	pos := parse(fs, args)
	need(pos, 1, "previews APP")
	c := newClient()
	var apps []store.App
	c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/previews", nil, &apps)
	var rows [][]string
	for _, a := range apps {
		rows = append(rows, []string{a.Name, a.GitBranch, a.Status, fmt.Sprintf("v%d", a.Release), strings.Join(a.Domains, ",")})
	}
	table("PREVIEW\tBRANCH\tSTATUS\tRELEASE\tDOMAINS", rows)
}

func cmdBuilds(args []string) {
	fs, project := flags("builds")
	pos := parse(fs, args)
	need(pos, 1, "builds APP [BUILD_ID]")
	c := newClient()
	if len(pos) > 1 {
		var b store.Build
		c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/builds/"+pos[1], nil, &b)
		fmt.Printf("%s  %s  %s\n%s\n", b.ID, b.Status, b.Source, b.Log)
		return
	}
	var bs []store.Build
	c.do("GET", c.projectPath(*project)+"/apps/"+pos[0]+"/builds", nil, &bs)
	var rows [][]string
	for _, b := range bs {
		rows = append(rows, []string{b.ID, b.Status, b.Source, b.Image, ago(b.CreatedAt)})
	}
	table("BUILD\tSTATUS\tSOURCE\tIMAGE\tCREATED", rows)
}

// ---- storage ------------------------------------------------------------------------------

func cmdVolumes(args []string) {
	fs, project := flags("volumes")
	driver := fs.String("driver", "local", "local|seaweedfs")
	size := fs.Int("size", 0, "size hint in MB")
	pos := parse(fs, args)
	c := newClient()
	pp := c.projectPath(*project)
	sub := "ls"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "ls", "list":
		var vs []store.Volume
		c.do("GET", pp+"/volumes", nil, &vs)
		var ns []store.Node
		c.do("GET", "/v1/nodes", nil, &ns)
		names := map[string]string{}
		for _, n := range ns {
			names[n.ID] = n.Name
		}
		var rows [][]string
		for _, v := range vs {
			node := "-"
			if v.NodeID != nil {
				node = names[*v.NodeID]
			}
			rows = append(rows, []string{v.Name, v.Driver, strconv.Itoa(v.Generation), v.DockerName, node, ago(v.CreatedAt)})
		}
		table("NAME\tDRIVER\tGEN\tDOCKER VOLUME\tNODE\tCREATED", rows)
	case "create":
		need(pos, 2, "volumes create NAME [--driver local|seaweedfs]")
		c.do("POST", pp+"/volumes", map[string]any{"name": pos[1], "driver": *driver, "size_mb": *size}, nil)
		fmt.Printf("created volume %s (%s)\n", pos[1], *driver)
	case "rm", "delete":
		need(pos, 2, "volumes rm NAME")
		c.do("DELETE", pp+"/volumes/"+pos[1], nil, nil)
		fmt.Printf("deleted volume %s\n", pos[1])
	default:
		fatal("unknown volumes subcommand %q", sub)
	}
}

func cmdSnapshots(args []string) {
	fs, project := flags("snapshots")
	note := fs.String("note", "", "note for a new snapshot")
	pos := parse(fs, args)
	need(pos, 1, "snapshots VOLUME [create [--note TEXT] | restore SNAPSHOT_ID]")
	c := newClient()
	base := c.projectPath(*project) + "/volumes/" + pos[0] + "/snapshots"
	sub := "ls"
	if len(pos) > 1 {
		sub = pos[1]
	}
	switch sub {
	case "ls", "list":
		var ss []store.Snapshot
		c.do("GET", base, nil, &ss)
		var rows [][]string
		for _, s := range ss {
			rows = append(rows, []string{s.ID, s.Status, bytesHuman(s.SizeBytes), s.Store, s.DockerName, s.Note, ago(s.CreatedAt), s.Error})
		}
		table("SNAPSHOT\tSTATUS\tSIZE\tSTORE\tFROM\tNOTE\tCREATED\tERROR", rows)
	case "create":
		var s store.Snapshot
		c.do("POST", base+"?wait=true", map[string]string{"note": *note}, &s)
		fmt.Printf("snapshot %s of %s: %s (%s)\n", s.ID, pos[0], s.Status, bytesHuman(s.SizeBytes))
	case "restore":
		need(pos, 3, "snapshots VOLUME restore SNAPSHOT_ID")
		var out struct {
			Volume     store.Volume `json:"volume"`
			Redeployed []string     `json:"redeployed"`
		}
		c.do("POST", base+"/"+pos[2]+"/restore", nil, &out)
		fmt.Printf("restored %s into %s (generation %d); redeploying: %s\n", pos[2], out.Volume.DockerName, out.Volume.Generation, strings.Join(out.Redeployed, ", "))
	case "rm", "delete":
		need(pos, 3, "snapshots VOLUME rm SNAPSHOT_ID")
		c.do("DELETE", base+"/"+pos[2], nil, nil)
		fmt.Printf("deleted snapshot %s\n", pos[2])
	default:
		fatal("unknown snapshots subcommand %q", sub)
	}
}

// ---- templates & databases -------------------------------------------------------------------

func cmdTemplates(args []string) {
	var rows [][]string
	for _, t := range templates.List() {
		persist := ""
		if t.DataPath != "" {
			persist = "yes"
		}
		rows = append(rows, []string{t.Name, t.Category, t.Image, strconv.Itoa(t.Port), persist, t.Description})
	}
	table("TEMPLATE\tCATEGORY\tIMAGE\tPORT\tPERSISTENT\tDESCRIPTION", rows)
	fmt.Println("\ncreate one with: launchit db create postgres mydb   (or any template name)")
}

func cmdDB(args []string) {
	fs, project := flags("db")
	var domains multi
	fs.Var(&domains, "domain", "public domain (for web templates)")
	pos := parse(fs, args)
	need(pos, 2, "db create TYPE [NAME]")
	if pos[0] != "create" {
		fatal("usage: launchit db create TYPE [NAME]")
	}
	name := pos[1]
	if len(pos) > 2 {
		name = pos[2]
	}
	c := newClient()
	var out struct {
		App  store.App `json:"app"`
		Conn string    `json:"connection_url"`
		Host string    `json:"internal_host"`
	}
	c.do("POST", c.projectPath(*project)+"/templates/"+pos[1], map[string]any{"name": name, "domains": []string(domains)}, &out)
	fmt.Printf("created %s from template %s (release v%d)\n  internal host:  %s\n  connection URL: %s\n", out.App.Name, pos[1], out.App.Release, out.Host, out.Conn)
	fmt.Printf("\nLink it to an app:  launchit env APP set DATABASE_URL='%s'\n", out.Conn)
}

// ---- cluster ----------------------------------------------------------------------------------

func cmdNodes(args []string) {
	fs := flag.NewFlagSet("nodes", flag.ExitOnError)
	pos := parse(fs, args)
	c := newClient()
	sub := "ls"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "ls", "list":
		var ns []store.Node
		c.do("GET", "/v1/nodes", nil, &ns)
		var rows [][]string
		for _, n := range ns {
			labels := []string{}
			for k, v := range n.Labels {
				labels = append(labels, k+"="+v)
			}
			sort.Strings(labels)
			rows = append(rows, []string{n.Name, n.Status, n.Address, strconv.Itoa(n.CPUs), fmt.Sprintf("%d/%d MB", n.ReservedMemMB, n.MemoryMB),
				strconv.Itoa(n.Containers), strings.Join(labels, ","), n.Version, ago(n.LastHeartbeat)})
		}
		table("NODE\tSTATUS\tADDRESS\tCPUS\tMEM RESERVED\tCONTAINERS\tLABELS\tVERSION\tHEARTBEAT", rows)
	case "drain", "activate":
		need(pos, 2, "nodes "+sub+" NODE")
		c.do("POST", "/v1/nodes/"+pos[1]+"/"+sub, nil, nil)
		fmt.Printf("node %s: %s\n", pos[1], map[string]string{"drain": "draining (containers will move)", "activate": "ready"}[sub])
	case "rm", "delete":
		need(pos, 2, "nodes rm NODE")
		c.do("DELETE", "/v1/nodes/"+pos[1], nil, nil)
		fmt.Printf("removed node %s\n", pos[1])
	default:
		fatal("unknown nodes subcommand %q", sub)
	}
}

func cmdCluster(args []string) {
	c := newClient()
	var info map[string]any
	c.do("GET", "/v1/cluster", nil, &info)
	keys := make([]string, 0, len(info))
	for k := range info {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("%-16s %v\n", k, info[k])
	}
	fmt.Printf("\nJoin a node:\n  launchit agent --server %s --join-token %v\n", c.cfg.Server, info["join_token"])
}

func cmdEvents(args []string) {
	fs, project := flags("events")
	follow := fs.Bool("f", false, "follow")
	parse(fs, args)
	c := newClient()
	if *follow {
		resp := c.req("GET", "/v1/events/stream", nil, "")
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var e store.Event
			if err := jsonUnmarshal(line[6:], &e); err == nil {
				fmt.Printf("%s  %-18s %s\n", e.At.Local().Format("15:04:05"), e.Kind, e.Message)
			}
		}
		return
	}
	q := ""
	if *project != "" {
		q = "?project=" + url.QueryEscape(*project)
	}
	var evs []store.Event
	c.do("GET", "/v1/events"+q, nil, &evs)
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		fmt.Printf("%s  %-18s %s\n", e.At.Local().Format("01-02 15:04:05"), e.Kind, e.Message)
	}
}

func cmdUsers(args []string) {
	fs := flag.NewFlagSet("users", flag.ExitOnError)
	admin := fs.Bool("admin", false, "grant admin")
	name := fs.String("name", "", "display name")
	pos := parse(fs, args)
	c := newClient()
	if len(pos) == 0 || pos[0] == "ls" {
		var us []store.User
		c.do("GET", "/v1/users", nil, &us)
		var rows [][]string
		for _, u := range us {
			rows = append(rows, []string{u.Email, u.Name, strconv.FormatBool(u.IsAdmin), ago(u.CreatedAt)})
		}
		table("EMAIL\tNAME\tADMIN\tCREATED", rows)
		return
	}
	need(pos, 2, "users create EMAIL [--admin] [--name NAME]")
	var out struct {
		User  store.User `json:"user"`
		Token string     `json:"token"`
	}
	c.do("POST", "/v1/users", map[string]any{"email": pos[1], "name": *name, "admin": *admin}, &out)
	fmt.Printf("created %s\ntoken (shown once): %s\n\nThey log in with:\n  launchit login --server %s --token %s\n", out.User.Email, out.Token, c.cfg.Server, out.Token)
}

func cmdAdmin(args []string) {
	fs := flag.NewFlagSet("admin", flag.ExitOnError)
	out := fs.String("o", "", "output file")
	pos := parse(fs, args)
	need(pos, 1, "admin backup [-o FILE] | admin restore FILE")
	c := newClient()
	switch pos[0] {
	case "backup":
		resp := c.req("GET", "/v1/admin/backup", nil, "")
		defer resp.Body.Close()
		w := io.Writer(os.Stdout)
		if *out == "" {
			*out = "launchit-backup-" + time.Now().Format("20060102-150405") + ".json"
		}
		if *out != "-" {
			f, err := os.Create(*out)
			if err != nil {
				fatal("%v", err)
			}
			defer f.Close()
			w = f
		}
		n, _ := io.Copy(w, resp.Body)
		if *out != "-" {
			fmt.Fprintf(os.Stderr, "wrote %s (%s)\n", *out, bytesHuman(n))
		}
	case "restore":
		need(pos, 2, "admin restore FILE")
		f, err := os.Open(pos[1])
		if err != nil {
			fatal("%v", err)
		}
		defer f.Close()
		resp := c.req("POST", "/v1/admin/restore", f, "application/json")
		resp.Body.Close()
		fmt.Println("restored control-plane state from", pos[1])
	default:
		fatal("usage: launchit admin backup [-o FILE] | admin restore FILE")
	}
}
