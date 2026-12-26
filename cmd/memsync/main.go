// Command memsync keeps Claude Code memory in sync across machines.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"memsync/internal/adopt"
	"memsync/internal/config"
	"memsync/internal/gitx"
	"memsync/internal/hooks"
	"memsync/internal/importer"
	"memsync/internal/logx"
	"memsync/internal/memfiles"
	"memsync/internal/projectkey"
	"memsync/internal/reconcile"
	"memsync/internal/syncer"
)

const version = "0.1.0"

const usage = `memsync — sync Claude Code memory across machines

Setup (once per machine):
  memsync init --repo <git url> [--host mac|windows|wsl] [--dir ~/.claude-memory-sync]
  memsync import --all [--map <slug>=<key>]      snapshot this machine's memory into the repo
  memsync reconcile --all | <key> | global        build one consolidated set (writes a report)
  memsync reconcile <key> --apply                 make the reviewed proposal live
  memsync adopt --all | [path]                    point projects at the shared memory

Daily (normally run by hooks):
  memsync sync [--detach] [--throttle 5m] [-q]
  memsync status | doctor
  memsync hooks install | uninstall
  memsync staging prune                           delete snapshots already reconciled
  memsync version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	logx.SetFile(config.LogPath())
	var err error
	switch os.Args[1] {
	case "init":
		err = cmdInit(os.Args[2:])
	case "import":
		err = cmdImport(os.Args[2:])
	case "reconcile":
		err = cmdReconcile(os.Args[2:])
	case "adopt":
		err = cmdAdopt(os.Args[2:])
	case "sync":
		err = cmdSync(os.Args[2:])
	case "status":
		err = cmdStatus()
	case "doctor":
		err = cmdDoctor()
	case "hook":
		err = cmdHook(os.Args[2:])
	case "hooks":
		err = cmdHooks(os.Args[2:])
	case "staging":
		err = cmdStaging(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("memsync", version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, syncer.ErrThrottled) {
			logx.Debugf("%v", err)
			return
		}
		logx.Errorf("%v", err)
		os.Exit(1)
	}
}

func loadConfig() (*config.Config, error) { return config.Load() }

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	repo := fs.String("repo", "", "git remote URL of the private memory repo (required unless the clone already exists)")
	host := fs.String("host", config.DetectHost(), "label for this machine: mac, windows, wsl")
	dir := fs.String("dir", config.DefaultRepoTilde, "clone location; must be the same ~-relative path on every machine")
	model := fs.String("model", "", "model alias for reconcile (default: claude's default)")
	noHooks := fs.Bool("no-hooks", false, "do not install Claude Code hooks")
	noAuto := fs.Bool("no-auto-adopt", false, "do not adopt projects automatically on session start")
	fs.Parse(args)

	if !gitx.Available() {
		return errors.New("git is not installed or not on PATH")
	}
	cfg := &config.Config{RepoTilde: *dir, Host: *host, Remote: *repo, Branch: "main", AutoAdopt: !*noAuto, Model: *model}
	if exe, err := os.Executable(); err == nil {
		if abs, err := filepath.EvalSymlinks(exe); err == nil {
			exe = abs
		}
		cfg.BinaryPath = exe
	}
	repoDir := cfg.RepoDir()
	switch {
	case gitx.IsRepo(repoDir):
		logx.Infof("using existing clone at %s", repoDir)
		if cfg.Remote == "" {
			cfg.Remote = gitx.RemoteURL(repoDir)
		}
	case *repo != "":
		logx.Infof("cloning %s into %s", *repo, repoDir)
		if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
			return err
		}
		if err := gitx.Clone(*repo, repoDir); err != nil {
			return err
		}
	default:
		return errors.New("--repo is required the first time")
	}
	if b := gitx.CurrentBranch(repoDir); b != "" {
		cfg.Branch = b
	} else if !gitx.HasCommits(repoDir) {
		if _, err := gitx.Run(repoDir, "checkout", "-q", "-b", cfg.Branch); err != nil {
			return err
		}
	}
	if _, err := syncer.EnsureRepoFiles(repoDir); err != nil {
		return err
	}
	if committed, err := gitx.CommitAll(repoDir, "memsync init on "+cfg.Host); err != nil {
		return err
	} else if committed && cfg.Remote != "" {
		if err := gitx.Push(repoDir, cfg.Branch); err != nil {
			logx.Warnf("initial push failed: %v", err)
		}
	}
	if err := cfg.Save(); err != nil {
		return err
	}
	if !*noHooks {
		if err := hooks.Install(config.UserSettingsPath(), cfg.BinaryPath, hooks.DefaultSpecs); err != nil {
			return fmt.Errorf("install hooks: %w", err)
		}
		logx.Infof("hooks installed in %s", config.UserSettingsPath())
	}
	logx.Infof("initialized. Next: memsync import --all")
	return nil
}

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	all := fs.Bool("all", false, "import every project with memory on this machine, plus global memory")
	key := fs.String("key", "", "project key override for a single project import")
	noPush := fs.Bool("no-push", false, "commit locally only")
	var maps mapFlag
	fs.Var(&maps, "map", "slug=key for projects whose path no longer exists (repeatable)")
	pos := parseAll(fs, args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if *all {
		res, err := importer.ImportAll(cfg, maps)
		if err != nil {
			return err
		}
		fmt.Printf("\nImported %d projects and %d global files on host %s:\n", len(res.Projects), res.Global, cfg.Host)
		for _, p := range res.Projects {
			mark := "  "
			if strings.HasPrefix(p.Key, importer.UnresolvedPrefix) {
				mark = "?!"
			}
			fmt.Printf("%s %-50s %3d files  %s\n", mark, p.Key, res.Copied[p.Key], p.Cwd)
		}
		return finish(cfg, "import on "+cfg.Host, *noPush)
	}
	path := "."
	if len(pos) > 0 {
		path = pos[0]
	}
	abs, _ := filepath.Abs(path)
	n, err := importer.ImportOne(cfg, abs, *key)
	if err != nil {
		return err
	}
	logx.Infof("imported %d files from %s", n, abs)
	return finish(cfg, "import on "+cfg.Host, *noPush)
}

// maxPrintedWarnings caps the per-key warning list on stdout; the report has all of them.
const maxPrintedWarnings = 10

func cmdReconcile(args []string) error {
	fs := flag.NewFlagSet("reconcile", flag.ExitOnError)
	all := fs.Bool("all", false, "reconcile every staged project (not global)")
	apply := fs.Bool("apply", false, "apply the proposal (runs the reconcile first if none exists)")
	noLLM := fs.Bool("no-llm", false, "mechanical pass only")
	model := fs.String("model", "", "model alias for the Claude call")
	noPush := fs.Bool("no-push", false, "commit locally only")
	pos := parseAll(fs, args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if *model != "" {
		cfg.Model = *model
	}
	var keys []string
	if *all {
		keys, err = reconcile.Keys(cfg)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			return errors.New("nothing staged; run memsync import --all on each machine first")
		}
	} else if len(pos) == 1 {
		keys = []string{pos[0]}
	} else {
		return errors.New("usage: memsync reconcile <key> | global | --all [--apply] [--no-llm]")
	}
	var failures []string
	for _, k := range keys {
		if strings.HasPrefix(k, importer.UnresolvedPrefix) {
			logx.Warnf("skipping %s: rename it to a real key first (git mv staging/%s staging/<host/owner/repo>)", k, k)
			continue
		}
		if *apply && reconcile.HasProposal(cfg, k) {
			if _, err := reconcile.Apply(cfg, k); err != nil {
				logx.Warnf("%s: %v", k, err)
				failures = append(failures, k)
			}
			continue
		}
		rep, err := reconcile.Run(cfg, k, reconcile.Options{NoLLM: *noLLM})
		if err != nil {
			// One key failing must not cost the others their run.
			logx.Warnf("%s: %v", k, err)
			failures = append(failures, k)
			continue
		}
		fmt.Printf("\n%s: %d inputs -> %d outputs, %d warnings. Report: %s\n", k, len(rep.Candidates), len(rep.Outputs), len(rep.Warnings), filepath.Join(cfg.ReconcileDir(k), "REPORT.md"))
		for i, w := range rep.Warnings {
			if i == maxPrintedWarnings {
				fmt.Printf("  ! ...and %d more, all in the report\n", len(rep.Warnings)-i)
				break
			}
			fmt.Printf("  ! %s\n", w)
		}
		if *apply {
			if len(rep.Warnings) > 0 {
				logx.Warnf("%s: proposal has warnings; review it and run: memsync reconcile %s --apply", k, k)
				continue
			}
			if _, err := reconcile.Apply(cfg, k); err != nil {
				logx.Warnf("%s: %v", k, err)
				failures = append(failures, k)
			}
		}
	}
	if err := finish(cfg, "reconcile on "+cfg.Host, *noPush); err != nil {
		return err
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d of %d keys failed: %s", len(failures), len(keys), strings.Join(failures, ", "))
	}
	return nil
}

func cmdAdopt(args []string) error {
	fs := flag.NewFlagSet("adopt", flag.ExitOnError)
	all := fs.Bool("all", false, "adopt every project on this machine whose path still exists")
	key := fs.String("key", "", "project key override")
	noPush := fs.Bool("no-push", false, "commit locally only")
	pos := parseAll(fs, args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if *all {
		projects, err := importer.Discover(nil)
		if err != nil {
			return err
		}
		for _, p := range projects {
			if !p.Resolved {
				logx.Warnf("%s: path unknown or gone, cannot adopt", p.Slug)
				continue
			}
			out, err := adopt.Adopt(cfg, p.Cwd, "")
			if err != nil {
				logx.Errorf("%s: %v", p.Cwd, err)
				continue
			}
			report(out, p.Cwd)
		}
		return finish(cfg, "adopt on "+cfg.Host, *noPush)
	}
	path := "."
	if len(pos) > 0 {
		path = pos[0]
	}
	abs, _ := filepath.Abs(path)
	if gitx.IsRepo(abs) {
		if top, err := gitx.TopLevel(abs); err == nil {
			abs = top
		}
	}
	out, err := adopt.Adopt(cfg, abs, *key)
	if err != nil {
		return err
	}
	report(out, abs)
	return finish(cfg, "adopt on "+cfg.Host, *noPush)
}

func report(o *adopt.Outcome, path string) {
	fmt.Printf("%s\n  key: %s\n  autoMemoryDirectory -> %s\n", path, o.Key, o.SettingsPath)
	if o.Migrated > 0 {
		fmt.Printf("  moved %d existing memory files into the live dir (backup: %s)\n", o.Migrated, o.Backup)
	}
	if o.Staged > 0 {
		fmt.Printf("  staged %d files for reconcile (backup: %s)\n", o.Staged, o.Backup)
	}
}

func finish(cfg *config.Config, msg string, noPush bool) error {
	return syncer.Sync(cfg, syncer.Options{Message: msg, NoPush: noPush})
}

func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	detach := fs.Bool("detach", false, "run in the background and return immediately")
	throttle := fs.Duration("throttle", 0, "skip if a sync finished more recently than this")
	noPush := fs.Bool("no-push", false, "commit and merge but do not push")
	quiet := fs.Bool("q", false, "log to file only")
	fs.Parse(args)
	logx.Quiet = *quiet
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if *detach {
		bg := []string{"sync", "-q"}
		if *throttle > 0 {
			bg = append(bg, "--throttle", throttle.String())
		}
		return hooks.Detach(bg)
	}
	return syncer.Sync(cfg, syncer.Options{Throttle: *throttle, NoPush: *noPush})
}

func cmdHook(args []string) error {
	// Hooks must never break a session: swallow errors, log to file, print nothing.
	logx.Quiet = true
	if len(args) == 0 {
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return nil
	}
	in := hooks.ReadInput(os.Stdin)
	switch args[0] {
	case "session-start":
		if out, did, err := adopt.AutoAdopt(cfg, in.Cwd); err != nil {
			logx.Errorf("auto-adopt %s: %v", in.Cwd, err)
		} else if did {
			logx.Infof("auto-adopted %s as %s (effective next session)", in.Cwd, out.Key)
		}
		if err := syncer.Sync(cfg, syncer.Options{}); err != nil && !errors.Is(err, syncer.ErrThrottled) {
			logx.Errorf("session-start sync: %v", err)
		}
	case "prompt":
		_ = hooks.Detach([]string{"sync", "-q", "--throttle", "5m"})
	case "stop":
		_ = hooks.Detach([]string{"sync", "-q", "--throttle", "60s"})
	case "session-end":
		_ = hooks.Detach([]string{"sync", "-q"})
	}
	return nil
}

func cmdHooks(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: memsync hooks install|uninstall")
	}
	switch args[0] {
	case "install":
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		if cfg.BinaryPath == "" {
			cfg.BinaryPath, _ = os.Executable()
			_ = cfg.Save()
		}
		return hooks.Install(config.UserSettingsPath(), cfg.BinaryPath, hooks.DefaultSpecs)
	case "uninstall":
		return hooks.Uninstall(config.UserSettingsPath())
	}
	return errors.New("usage: memsync hooks install|uninstall")
}

func cmdStaging(args []string) error {
	if len(args) == 0 || args[0] != "prune" {
		return errors.New("usage: memsync staging prune")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	keys, err := reconcile.Keys(cfg)
	if err != nil {
		return err
	}
	n := 0
	for _, k := range keys {
		if reconcile.HasProposal(cfg, k) || !hasMD(cfg.LiveDir(k)) {
			logx.Warnf("keeping staging/%s: not applied yet", k)
			continue
		}
		if err := os.RemoveAll(cfg.StagingDir(k)); err != nil {
			return err
		}
		n++
	}
	if hasMD(cfg.GlobalDir()) && !reconcile.HasProposal(cfg, reconcile.GlobalKey) {
		_ = os.RemoveAll(filepath.Join(cfg.RepoDir(), "staging", "global"))
	}
	logx.Infof("pruned %d staged projects", n)
	return finish(cfg, "staging prune on "+cfg.Host, false)
}

func hasMD(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			return true
		}
	}
	return false
}

func cmdStatus() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	state, _ := config.LoadState()
	fmt.Printf("host:      %s\nrepo:      %s (%s)\nbranch:    %s\n", cfg.Host, cfg.RepoDir(), cfg.Remote, cfg.Branch)
	if state.LastSync.IsZero() {
		fmt.Println("last sync: never")
	} else {
		fmt.Printf("last sync: %s (%s ago)\n", state.LastSync.Local().Format(time.RFC3339), time.Since(state.LastSync).Round(time.Second))
	}
	dirty, _ := gitx.IsDirty(cfg.RepoDir())
	fmt.Printf("dirty:     %v\nhooks:     %v\n", dirty, hooks.Installed(config.UserSettingsPath()))

	fmt.Println("\nlive projects:")
	live := filepath.Join(cfg.RepoDir(), "projects")
	_ = filepath.Walk(live, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Name() != "MEMORY.md" {
			return nil
		}
		rel, _ := filepath.Rel(live, filepath.Dir(p))
		b, _ := os.ReadFile(p)
		l, s, over := memfiles.CheckIndexLimits(b)
		flag := ""
		if over {
			flag = "  OVER LIMIT"
		}
		fmt.Printf("  %-50s %3d index lines, %5d bytes%s\n", filepath.ToSlash(rel), l, s, flag)
		return nil
	})
	keys, _ := reconcile.Keys(cfg)
	if len(keys) > 0 {
		fmt.Println("\nstaged (awaiting reconcile/prune):")
		for _, k := range keys {
			st := ""
			if reconcile.HasProposal(cfg, k) {
				st = "  proposal pending review"
			}
			fmt.Printf("  %s%s\n", k, st)
		}
	}
	projects, _ := importer.Discover(nil)
	if len(projects) > 0 {
		fmt.Println("\nlocal memory not yet adopted:")
		for _, p := range projects {
			fmt.Printf("  %-60s %3d files  %s\n", p.Slug, p.Files, p.Cwd)
		}
	}
	return nil
}

func cmdDoctor() error {
	ok := true
	check := func(cond bool, good, bad string) {
		if cond {
			fmt.Printf("  ok   %s\n", good)
		} else {
			ok = false
			fmt.Printf("  FAIL %s\n", bad)
		}
	}
	check(gitx.Available(), "git found", "git not found on PATH")
	r := &reconcile.ClaudeRunner{}
	check(r.Available(), "claude CLI found", "claude CLI not found (reconcile needs --no-llm)")
	cfg, err := loadConfig()
	check(err == nil, "config present at "+config.StateDir(), "not initialized: run memsync init")
	if err != nil {
		return nil
	}
	repo := cfg.RepoDir()
	check(gitx.IsRepo(repo), "repo clone at "+repo, "repo missing at "+repo)
	if gitx.IsRepo(repo) {
		check(!gitx.MergeInProgress(repo), "no merge in progress", "merge in progress; run memsync sync")
		ferr := gitx.Fetch(repo)
		check(ferr == nil, "remote reachable", fmt.Sprintf("cannot fetch: %v", ferr))
		markers := 0
		overs := 0
		for _, sub := range []string{"projects", "global"} {
			_ = filepath.Walk(filepath.Join(repo, sub), func(p string, info os.FileInfo, err error) error {
				if err != nil || info.IsDir() || !strings.HasSuffix(p, ".md") {
					return nil
				}
				b, _ := os.ReadFile(p)
				if memfiles.HasConflictMarkers(b) {
					markers++
				}
				if info.Name() == "MEMORY.md" {
					if _, _, over := memfiles.CheckIndexLimits(b); over {
						overs++
					}
				}
				return nil
			})
		}
		check(markers == 0, "no conflict markers", fmt.Sprintf("%d files with conflict markers", markers))
		check(overs == 0, "all MEMORY.md within load limits", fmt.Sprintf("%d MEMORY.md over limits", overs))
	}
	check(hooks.Installed(config.UserSettingsPath()), "hooks installed", "hooks missing: memsync hooks install")
	if cfg.BinaryPath != "" {
		_, serr := os.Stat(cfg.BinaryPath)
		check(serr == nil, "hook binary exists: "+cfg.BinaryPath, "hook binary missing: "+cfg.BinaryPath)
	}
	if _, lerr := os.Stat(config.LockPath()); lerr == nil {
		fmt.Println("  note lock file present (a sync is running, or it is stale and will be replaced after 5 minutes)")
	}
	keys, _ := reconcile.Keys(cfg)
	var unresolved []string
	for _, k := range keys {
		if strings.HasPrefix(k, importer.UnresolvedPrefix) {
			unresolved = append(unresolved, k)
		}
	}
	sort.Strings(unresolved)
	check(len(unresolved) == 0, "no unresolved staging entries", "unresolved staging entries: "+strings.Join(unresolved, ", "))
	if ok {
		fmt.Println("all good")
	}
	return nil
}

// parseAll parses flags even when they follow positional arguments, and
// returns the positional arguments in order.
func parseAll(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			os.Exit(2)
		}
		if fs.NArg() == 0 {
			return pos
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// mapFlag collects repeated slug=key pairs.
type mapFlag map[string]string

func (m *mapFlag) String() string { return fmt.Sprint(map[string]string(*m)) }
func (m *mapFlag) Set(v string) error {
	if *m == nil {
		*m = map[string]string{}
	}
	i := strings.Index(v, "=")
	if i <= 0 {
		return errors.New("expected slug=key")
	}
	k := v[i+1:]
	if !projectkey.ValidKey(k) {
		return fmt.Errorf("invalid key %q", k)
	}
	(*m)[v[:i]] = k
	return nil
}
