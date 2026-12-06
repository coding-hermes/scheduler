package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/coding-hermes/scheduler/internal/config"
	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/version"
)

// CronJob mirrors the actual Hermes cron job config format.
type CronJob struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Skills   []string `json:"skills,omitempty"`
	Model    string   `json:"model,omitempty"`
	Provider string   `json:"provider,omitempty"`
	Enabled  bool     `json:"enabled"`
	Schedule struct {
		Kind    string `json:"kind"`
		Expr    string `json:"expr,omitempty"`
		Minutes int    `json:"minutes,omitempty"`
		Display string `json:"display"`
	} `json:"schedule"`
	Prompt string `json:"prompt,omitempty"`
}

var workdirRe = regexp.MustCompile(`[Ww]orkdir(?:\s*:\s*|\s+)(\S+)`)

// errJobsFileAbsent is returned by loadJobs when the jobs file does not
// exist (SCHED-GAP-184): a fresh machine has no ~/.hermes/cron/jobs.json
// yet, and that is an empty import set — not a fatal condition. The
// migrate-dry / migrate call site checks it with errors.Is and proceeds
// with zero jobs.
var errJobsFileAbsent = errors.New("jobs.json absent")

func main() {
	jobsFile := flag.String("jobs", os.ExpandEnv("$HOME/.hermes/cron/jobs.json"), "Path to cron jobs.json")
	dbFile := flag.String("db", os.ExpandEnv("$HOME/.hermes/coding-hermes/scheduler.db"), "SQLite database path")
	dryRun := flag.Bool("dry-run", false, "Print what would be imported without writing")
	showVersion := flag.Bool("version", false, "Print version/build info and exit")
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [flags]\n\n", os.Args[0])
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "Imports Hermes cron jobs from jobs.json into the scheduler database.\n\n")
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "Eligibility: only coding-hermes jobs are imported — the job name\n(case-insensitive) or any skill must mention \"coding-hermes\" or \"foreman\", and\nthe job prompt must contain a workdir path (e.g. \"Workdir: /home/...\").\nIneligible jobs are skipped with a per-job SKIP reason.\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	// --version exits before any state is touched (DB, jobs file).
	if *showVersion {
		fmt.Printf("migrate %s (commit: %s, built: %s)\n",
			version.Current(), version.CurrentCommit(), version.CurrentBuildDate())
		return
	}

	jobs, err := loadJobs(*jobsFile)
	if errors.Is(err, errJobsFileAbsent) {
		// SCHED-GAP-184: a fresh machine has no jobs.json yet — an empty
		// import set, not a fatal error. Log and proceed with zero jobs.
		log.Printf("jobs.json %s not found — no cron jobs to migrate\n", *jobsFile)
		jobs = nil
	} else if err != nil {
		log.Fatalf("FATAL: load jobs: %v", err)
	}
	log.Printf("Loaded %d jobs from %s", len(jobs), *jobsFile)

	db, err := database.InitDB(*dbFile)
	if err != nil {
		log.Fatalf("FATAL: database init: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	imported := 0
	skipped := 0

	for _, j := range jobs {
		if !isCodingHermesJob(j) {
			log.Printf("SKIP %s: not a coding-hermes job (name/skills must mention coding-hermes/foreman)", j.Name)
			skipped++
			continue
		}

		name := projectName(j)
		workdir := extractWorkdir(j)

		if workdir == "" {
			log.Printf("SKIP %s: no workdir found in prompt", name)
			skipped++
			continue
		}

		if !*dryRun {
			// Check if already imported.
			_, err := database.GetProject(ctx, db, name)
			if err == nil {
				log.Printf("SKIP %s: already exists", name)
				skipped++
				continue
			}
		}

		model := j.Model
		if model == "" {
			model = config.DefaultModel
		}
		provider := j.Provider
		if provider == "" {
			provider = config.DefaultProvider
		}

		if *dryRun {
			log.Printf("DRY-RUN: %s (w=%d p=%d workdir=%s model=%s provider=%s enabled=%v schedule=%s)",
				name, 10, 5, workdir, model, provider, j.Enabled, j.Schedule.Display)
			imported++
			continue
		}

		p := &database.Project{
			Name:      name,
			RepoURL:   fmt.Sprintf("local:%s", workdir),
			Workdir:   workdir,
			Weight:    10,
			Priority:  5,
			CooldownS: 900,
			DecayRate: 1.0,
			Model:     model,
			Provider:  provider,
			Enabled:   j.Enabled,
		}

		if err := database.CreateProject(ctx, db, p); err != nil {
			log.Printf("ERROR importing %s: %v", name, err)
			continue
		}
		log.Printf("IMPORTED %s (w=%d p=%d workdir=%s schedule=%s)",
			name, p.Weight, p.Priority, workdir, j.Schedule.Display)
		imported++
	}

	log.Printf("Done: %d imported, %d skipped", imported, skipped)

	if *dryRun {
		fmt.Println("\nRun without --dry-run to perform the import.")
	}
}

func loadJobs(path string) ([]CronJob, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// SCHED-GAP-184: missing jobs.json on a fresh machine is an
			// empty import set, not a fatal error.
			return nil, errJobsFileAbsent
		}
		return nil, err
	}
	var wrapper struct {
		Jobs []CronJob `json:"jobs"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil, fmt.Errorf("parse jobs.json: %w", err)
	}
	return wrapper.Jobs, nil
}

func isCodingHermesJob(j CronJob) bool {
	for _, s := range j.Skills {
		if strings.Contains(s, "coding-hermes") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(j.Name), "coding-hermes") ||
		strings.Contains(strings.ToLower(j.Name), "foreman")
}

func extractWorkdir(j CronJob) string {
	matches := workdirRe.FindStringSubmatch(j.Prompt)
	if len(matches) >= 2 {
		wd := strings.TrimRight(matches[1], ".,;:")
		return wd
	}
	return ""
}

func projectName(j CronJob) string {
	// Prefer workdir basename for clean project keys.
	wd := extractWorkdir(j)
	if wd != "" {
		return filepath.Base(wd)
	}
	// Fallback: clean the job name.
	name := strings.TrimSuffix(strings.TrimSuffix(j.Name, " coding-hermes-foreman"), " coding-hermes")
	name = strings.ReplaceAll(name, " ", "-")
	name = strings.ToLower(name)
	if name == "" || name == "coding-hermes" {
		name = fmt.Sprintf("unknown-%s", j.ID[:8])
	}
	return name
}
