package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is projects.yaml.
type Config struct {
	Login    string           `yaml:"login"`
	Cursus   int              `yaml:"cursus"`
	Hide     []string         `yaml:"hide"`
	Projects map[string]Extra `yaml:"projects"`
}

// Extra is what the YAML adds on top of the intra.
type Extra struct {
	Title       string   `yaml:"title"`
	Slug        string   `yaml:"slug"` // intra slug when it differs from the key
	Description string   `yaml:"description"`
	Stack       []string `yaml:"stack"`
	Repo        string   `yaml:"repo"`
	Screenshot  string   `yaml:"screenshot"`
	Port        int      `yaml:"port"`
}

type Project struct {
	Key string
	Extra
	Status    string // finished | in_progress | ...
	Mark      *int
	Validated bool
	MarkedAt  *time.Time
	StartedAt time.Time
	Live      bool
}

func (p Project) HasApp() bool { return p.Port > 0 }

func (p Project) StatusLabel() string {
	switch {
	case p.Status == "finished" && p.Validated:
		return "Validated"
	case p.Status == "finished":
		return "Failed"
	case p.Status == "" || p.Status == "in_progress" || p.Status == "searching_a_group" || p.Status == "creating_group" || p.Status == "waiting_for_correction":
		return "In progress"
	}
	return strings.ReplaceAll(p.Status, "_", " ")
}

func (p Project) MarkText() string {
	if p.Mark == nil || p.Status != "finished" {
		return ""
	}
	return strconv.Itoa(*p.Mark)
}

// Catalog merges the intra and projects.yaml and keeps the last good copy of each, so
// a failed refresh never empties the site.
type Catalog struct {
	intra       *Intra
	projectsURL string
	appHost     string

	configEvery, intraEvery, retryEvery time.Duration

	mu    sync.RWMutex
	cfg   Config
	users []ProjectUser
}

func NewCatalog(intra *Intra, projectsURL, appHost string, fallback []byte) (*Catalog, error) {
	cfg, err := parseConfig(fallback)
	if err != nil {
		return nil, fmt.Errorf("embedded projects.yaml: %w", err)
	}
	return &Catalog{intra: intra, projectsURL: projectsURL, appHost: appHost,
		configEvery: 10 * time.Minute, intraEvery: 30 * time.Minute, retryEvery: time.Minute,
		cfg: cfg}, nil
}

// parseConfig rejects a projects.yaml that parses but would empty or break the site.
func parseConfig(b []byte) (Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return Config{}, err
	}
	if cfg.Login == "" || cfg.Cursus == 0 || len(cfg.Projects) == 0 {
		return Config{}, errors.New("login, cursus and projects are required")
	}
	for key, x := range cfg.Projects {
		if x.Port < 0 || x.Port > 65535 {
			return Config{}, fmt.Errorf("%s: invalid port %d", key, x.Port)
		}
	}
	return cfg, nil
}

// Run refreshes the YAML every 10 minutes and the intra every 30, until ctx ends. A
// failed refresh is tried again after a minute.
func (c *Catalog) Run(ctx context.Context) {
	next := func(what string, err error, every time.Duration) time.Duration {
		if err != nil {
			log.Printf("%s: keeping previous copy: %v", what, err)
			return min(c.retryEvery, every)
		}
		return every
	}
	config := func() time.Duration { return next("projects.yaml", c.refreshConfig(ctx), c.configEvery) }
	intra := func() time.Duration { return next("intra", c.refreshIntra(ctx), c.intraEvery) }

	configTimer := time.NewTimer(config())
	defer configTimer.Stop()
	intraTimer := time.NewTimer(intra())
	defer intraTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-configTimer.C:
			configTimer.Reset(config())
		case <-intraTimer.C:
			intraTimer.Reset(intra())
		}
	}
}

const maxConfigSize = 1 << 20

func (c *Catalog) refreshConfig(ctx context.Context) error {
	if c.projectsURL == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.projectsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	// One byte more than allowed, to tell a file cut at the limit from one that fits.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigSize+1))
	if err != nil {
		return err
	}
	if len(body) > maxConfigSize {
		return fmt.Errorf("larger than %d bytes", maxConfigSize)
	}
	cfg, err := parseConfig(body)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
	return nil
}

func (c *Catalog) refreshIntra(ctx context.Context) error {
	if c.intra == nil {
		return nil
	}
	c.mu.RLock()
	login := c.cfg.Login
	c.mu.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	users, err := c.intra.ProjectsUsers(ctx, login)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.users = users
	c.mu.Unlock()
	log.Printf("intra: %d projects_users for %s", len(users), login)
	return nil
}

// Projects returns the merged list with the running apps marked Live.
func (c *Catalog) Projects() []Project {
	out := c.merged()
	c.probe(out)
	return out
}

// merged is the catalog without probing the apps: in progress first, then most recently marked.
func (c *Catalog) merged() []Project {
	c.mu.RLock()
	cfg, users := c.cfg, c.users
	c.mu.RUnlock()

	bySlug := map[string]string{} // intra slug -> key
	for key, x := range cfg.Projects {
		bySlug[cmpOr(x.Slug, key)] = key
	}

	seen := map[string]bool{}
	var out []Project
	for _, u := range users {
		if u.Project.ParentID != nil || !slices.Contains(u.CursusIDs, cfg.Cursus) || hidden(cfg.Hide, u.Project.Slug) {
			continue
		}
		key, ok := bySlug[u.Project.Slug]
		if !ok {
			key = strings.TrimPrefix(u.Project.Slug, "42cursus-")
		}
		x := cfg.Projects[key]
		x.Title = cmpOr(x.Title, u.Project.Name)
		p := Project{
			Key: key, Extra: x, Status: u.Status, Mark: u.FinalMark,
			Validated: u.Validated != nil && *u.Validated, MarkedAt: u.MarkedAt, StartedAt: u.CreatedAt,
		}
		seen[key] = true
		out = append(out, p)
	}
	// Projects the intra does not know about yet are work in progress by definition.
	for key, x := range cfg.Projects {
		if !seen[key] {
			x.Title = cmpOr(x.Title, key)
			out = append(out, Project{Key: key, Extra: x})
		}
	}

	slices.SortFunc(out, func(a, b Project) int {
		ai, bi := a.StatusLabel() == "In progress", b.StatusLabel() == "In progress"
		if ai != bi {
			if ai {
				return -1
			}
			return 1
		}
		// The key breaks ties: out comes from a map, in a different order every time.
		return cmp.Or(sortTime(b).Compare(sortTime(a)), strings.Compare(a.Key, b.Key))
	})
	return out
}

func (c *Catalog) Project(key string) (Project, bool) {
	ps := c.merged()
	if i := slices.IndexFunc(ps, func(p Project) bool { return p.Key == key }); i >= 0 {
		c.probe(ps[i : i+1])
		return ps[i], true
	}
	return Project{}, false
}

// Port is the app port of a project, 0 when it has none. Cheap: no intra, no probing.
func (c *Catalog) Port(key string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Projects[key].Port
}

// probe marks a project Live when something accepts connections on its port.
func (c *Catalog) probe(ps []Project) {
	if c.appHost == "" {
		return
	}
	var wg sync.WaitGroup
	for i := range ps {
		if !ps[i].HasApp() {
			continue
		}
		wg.Add(1)
		go func(p *Project) {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(c.appHost, strconv.Itoa(p.Port)), 400*time.Millisecond)
			if err == nil {
				conn.Close()
				p.Live = true
			}
		}(&ps[i])
	}
	wg.Wait()
}

func sortTime(p Project) time.Time {
	if p.MarkedAt != nil {
		return *p.MarkedAt
	}
	return p.StartedAt
}

func hidden(patterns []string, slug string) bool {
	for _, pat := range patterns {
		if ok, _ := path.Match(pat, slug); ok {
			return true
		}
	}
	return false
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
