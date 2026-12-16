package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/spf13/cobra"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/nlmcleanup"
	"github.com/nextlevelbuilder/goclaw/internal/nlmdoc"
)

// nlmCleanupMaxRPS caps --rps: the rclone GCP project's Drive quota is shared.
const nlmCleanupMaxRPS = 10

// nlmCleanupOpts are the parsed flags of `goclaw nlm-cleanup`.
type nlmCleanupOpts struct {
	TenantSlug     string
	Root           string
	ScopeID8s      []string
	Apply          bool
	ContentCheck   string
	SamplePerScope int
	BatchSize      int
	MaxTrash       int
	RPS            float64
	LogDir         string
	// CreatedBefore is an RFC3339 timestamp or YYYY-MM-DD (UTC); required with --apply.
	CreatedBefore         string
	AllowNoPointerOverlap bool
	// UntrashFromLog is the batch-log directory to restore from (restore mode).
	UntrashFromLog string
	// OnlyIDsFile (restore mode only) limits --untrash-from-log to the ids in
	// this file that the batch logs also name.
	OnlyIDsFile string
	// VerifyLog is the batch-log directory to check against nlm_notebooks
	// (verify mode: database only, never Drive).
	VerifyLog string
	// InspectPointers looks up every nlm_notebooks doc on Drive (GET only) and
	// reports where it lives; no listing, no export, no writes.
	InspectPointers bool
}

// parseCreatedBefore accepts RFC3339 or a bare UTC date.
func parseCreatedBefore(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("--created-before %q: want RFC3339 or YYYY-MM-DD", s)
}

// describeDSN returns "host=… dbname=…" for the report, never credentials, and
// never echoes input it cannot parse.
func describeDSN(dsn string) string {
	const fallback = "host=? dbname=?"
	dsn = strings.TrimSpace(dsn)
	host, db := "", ""
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return fallback
		}
		// An '@' that did not end up in userinfo means the authority was split
		// in the wrong place (e.g. an unescaped '/' in the password).
		if u.User == nil && strings.Contains(dsn, "@") {
			return fallback
		}
		host, db = u.Host, strings.TrimPrefix(u.Path, "/")
	} else {
		// Quotes or escapes make the key=value split unreliable: never guess.
		if strings.ContainsAny(dsn, `'"\`) {
			return fallback
		}
		for _, kv := range strings.Fields(dsn) {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			switch k {
			case "host":
				host = v
			case "dbname":
				db = v
			}
		}
	}
	if !dsnHostRe.MatchString(host) || !dsnDBNameRe.MatchString(db) {
		return fallback
	}
	return fmt.Sprintf("host=%s dbname=%s", host, db)
}

var (
	dsnHostRe   = regexp.MustCompile(`^(?:[A-Za-z0-9.\-]+|\[[0-9A-Fa-f:.]+\])(?::[0-9]{1,5})?$`)
	dsnDBNameRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)
)

// validate rejects unsafe or incomplete combinations before any I/O.
func (o *nlmCleanupOpts) validate() error {
	if o.RPS < 0 || o.RPS > nlmCleanupMaxRPS {
		return fmt.Errorf("--rps must be between 0 and %d (the Drive quota is shared with other rclone users)", nlmCleanupMaxRPS)
	}
	if strings.TrimSpace(o.OnlyIDsFile) != "" && strings.TrimSpace(o.UntrashFromLog) == "" {
		return fmt.Errorf("--only-ids-file is only valid together with --untrash-from-log")
	}
	if o.InspectPointers {
		if o.Apply || strings.TrimSpace(o.UntrashFromLog) != "" || strings.TrimSpace(o.VerifyLog) != "" ||
			len(o.ScopeID8s) > 0 || strings.TrimSpace(o.CreatedBefore) != "" || o.MaxTrash != 0 || strings.TrimSpace(o.OnlyIDsFile) != "" {
			return fmt.Errorf("--inspect-pointers cannot be combined with --apply, --untrash-from-log, --verify-log, --scope-id8, --created-before, --max-trash or --only-ids-file")
		}
		if strings.TrimSpace(o.TenantSlug) == "" {
			return fmt.Errorf("--inspect-pointers needs --tenant-slug")
		}
		return nil
	}
	if strings.TrimSpace(o.VerifyLog) != "" {
		// Verify mode: batch logs vs nlm_notebooks; never touches Drive.
		if o.Apply || strings.TrimSpace(o.UntrashFromLog) != "" || len(o.ScopeID8s) > 0 ||
			strings.TrimSpace(o.CreatedBefore) != "" || o.MaxTrash != 0 {
			return fmt.Errorf("--verify-log cannot be combined with --apply, --untrash-from-log, --scope-id8, --created-before or --max-trash")
		}
		return nil
	}
	if strings.TrimSpace(o.UntrashFromLog) != "" {
		// Restore mode: reads batch logs only; no tenant, scopes or database.
		if len(o.ScopeID8s) > 0 || strings.TrimSpace(o.CreatedBefore) != "" || o.MaxTrash != 0 {
			return fmt.Errorf("--untrash-from-log cannot be combined with --scope-id8, --created-before or --max-trash")
		}
		return nil
	}
	if strings.TrimSpace(o.TenantSlug) == "" {
		return fmt.Errorf("--tenant-slug is required")
	}
	if len(o.ScopeID8s) == 0 {
		return fmt.Errorf("at least one --scope-id8 is required (no default: the target set must be explicit)")
	}
	for _, s := range o.ScopeID8s {
		if len(s) != 8 {
			return fmt.Errorf("--scope-id8 %q must be exactly 8 characters", s)
		}
	}
	switch o.ContentCheck {
	case nlmcleanup.ContentSample, nlmcleanup.ContentAll:
	default:
		return fmt.Errorf("--content-check must be %q or %q", nlmcleanup.ContentSample, nlmcleanup.ContentAll)
	}
	if o.Apply && o.ContentCheck != nlmcleanup.ContentAll {
		return fmt.Errorf("--apply requires --content-check=all")
	}
	if o.Apply && strings.TrimSpace(o.LogDir) == "" {
		return fmt.Errorf("--apply requires --log-dir")
	}
	if o.Apply && strings.TrimSpace(o.CreatedBefore) == "" {
		return fmt.Errorf("--apply requires --created-before (cutoff earlier than the fixed version's deploy time)")
	}
	if strings.TrimSpace(o.CreatedBefore) != "" {
		cb, err := parseCreatedBefore(o.CreatedBefore)
		if err != nil {
			return err
		}
		if cb.After(time.Now()) {
			return fmt.Errorf("--created-before %s is in the future; use the time ingest was disabled or earlier", cb.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

func nlmCleanupCmd() *cobra.Command {
	o := &nlmCleanupOpts{}
	cmd := &cobra.Command{
		Use:   "nlm-cleanup",
		Short: "Find (dry-run) or trash blank NotebookLM memory Docs left by failed provisioning",
		Long: "Lists goclaw-memory/<tenant>/user and reports the blank Google Docs whose title starts with\n" +
			"user-<id8>- for the given scope id8s, excluding every doc still referenced by nlm_notebooks.\n\n" +
			"DRY-RUN BY DEFAULT: nothing is written to Drive or disk. With --apply the matching docs are\n" +
			"moved to the Drive TRASH (recoverable ~30 days; never permanently deleted), in logged batches.\n" +
			"Re-run after an interrupt: trashed docs drop out of the listing, so it resumes.\n" +
			"--untrash-from-log <dir> restores what this tool trashed (ids with a trashed line in its own\n" +
			"batch logs, plus planned-only ids that Drive reports as trashed; dry-run unless --apply;\n" +
			"writes restore-NNNNN.jsonl and resumes).\n" +
			"--verify-log <dir> re-checks those logs against nlm_notebooks (database only, no Drive); run it\n" +
			"again after the service is back, and treat a non-zero exit as a conflict to restore.\n\n" +
			"BEFORE --apply:\n" +
			"  * The service's nlm ingest worker must be disabled on EVERY gateway instance\n" +
			"    (GOCLAW_NLM_INGEST_ENABLED=false, restart, wait for in-flight provisioning to finish) and stay\n" +
			"    disabled until --verify-log is clean. A running worker can adopt a doc this tool is about to trash.\n" +
			"  * --created-before must be the time ingest was disabled, or earlier (a future time is refused).\n" +
			"  * Of every identical title the OLDEST doc (all of them on a timestamp tie) is never touched: it is\n" +
			"    the one the service adopts. Expect one blank doc left per title.\n" +
			"  * Use the same --log-dir for every run, start with --max-trash 100, and check the database host\n" +
			"    printed on the first line.\n\n" +
			"Example (dry-run):\n" +
			"  goclaw nlm-cleanup --tenant-slug acme --scope-id8 a1a1a1a1 --scope-id8 b2b2b2b2\n",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("content-check") && o.Apply {
				o.ContentCheck = nlmcleanup.ContentAll
			}
			if err := o.validate(); err != nil {
				return err
			}
			return runNLMCleanup(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.TenantSlug, "tenant-slug", "", "tenant slug (folder name under the Drive root); required")
	f.StringVar(&o.Root, "root", "", "Drive root folder (default: $GOCLAW_NLM_DRIVE_ROOT or goclaw-memory)")
	f.StringArrayVar(&o.ScopeID8s, "scope-id8", nil, "8-char scope id prefix whose blank docs may be trashed (repeatable); required")
	f.BoolVar(&o.Apply, "apply", false, "move matching blank docs to the Drive trash (default: dry-run, no writes)")
	f.StringVar(&o.ContentCheck, "content-check", nlmcleanup.ContentSample, "sample (dry-run default) or all (required by --apply; exports every candidate)")
	f.IntVar(&o.SamplePerScope, "sample-per-scope", 20, "dry-run: candidates exported per scope when --content-check=sample")
	f.IntVar(&o.BatchSize, "batch-size", 100, "trashes per batch log")
	f.IntVar(&o.MaxTrash, "max-trash", 0, "stop after trashing this many docs (0 = no cap)")
	f.Float64Var(&o.RPS, "rps", 3, "Drive requests per second (also drives the time estimate)")
	f.StringVar(&o.LogDir, "log-dir", "", "directory for batch-NNNNN.jsonl logs (required with --apply)")
	f.StringVar(&o.CreatedBefore, "created-before", "", "only docs created before this (RFC3339 or YYYY-MM-DD, UTC); required with --apply")
	f.StringVar(&o.VerifyLog, "verify-log", "", "verify mode: compare the ids in the batch logs of this directory with the current nlm_notebooks (database only, never Drive); exits non-zero on any overlap")
	f.BoolVar(&o.InspectPointers, "inspect-pointers", false, "read-only: look up each nlm_notebooks doc on Drive (GET only) and report status, folder and title shape; needs --tenant-slug to say whether it sits in the listed user folder")
	f.StringVar(&o.OnlyIDsFile, "only-ids-file", "", "with --untrash-from-log: restore only the ids listed in this file (one per line) that the batch logs also name; --verify-log writes such a file (conflicts-*.txt) when it finds conflicts")
	f.StringVar(&o.UntrashFromLog, "untrash-from-log", "", "restore mode: batch-log directory; moves the ids this tool trashed back out of the Drive trash (dry-run unless --apply)")
	f.BoolVar(&o.AllowNoPointerOverlap, "allow-no-pointer-overlap", false, "skip the strict pointer gate (apply normally requires: pointer docs found in the listing == user-kind pointers in nlm_notebooks, and both non-zero); a mismatch normally means the wrong DB or folder, or a missing pointer doc. Do not use it unless that is understood")
	return cmd
}

// runNLMUntrash restores the ids listed (state "trashed") in this tool's batch
// logs. It needs no database: only the log directory and Drive access.
func runNLMUntrash(ctx context.Context, o *nlmCleanupOpts) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	tokens := nlmdoc.NewRcloneTokenSource(strings.TrimSpace(os.Getenv("GOCLAW_NLM_RCLONE_REMOTE")))
	drive := nlmcleanup.NewDriveClient(tokens, nil)
	mode := "DRY-RUN (no writes)"
	if o.Apply {
		mode = "APPLY (move out of trash)"
	}
	fmt.Printf("nlm-cleanup untrash %s | log dir %s | rps %.1f\n", mode, o.UntrashFromLog, o.RPS)
	ucfg := nlmcleanup.UntrashConfig{LogDir: o.UntrashFromLog, Apply: o.Apply, RPS: o.RPS}
	if strings.TrimSpace(o.OnlyIDsFile) != "" {
		listed, ierr := nlmcleanup.ReadIDsFile(o.OnlyIDsFile)
		if ierr != nil {
			return ierr
		}
		ucfg.OnlyIDs = make(map[string]struct{}, len(listed))
		for _, id := range listed {
			ucfg.OnlyIDs[id] = struct{}{}
		}
		fmt.Printf("restricted to %d ids from %s\n", len(ucfg.OnlyIDs), o.OnlyIDsFile)
	}
	rep, err := nlmcleanup.Untrash(ctx, drive, ucfg)
	fmt.Println(untrashSummary(rep, o.Apply))
	return err
}

// untrashSummary renders the restore counts. Only an apply run reads Drive, so
// a dry run cannot say how many planned-only ids are outside the trash.
func untrashSummary(rep nlmcleanup.UntrashReport, applied bool) string {
	notTrashed := "not checked"
	if applied {
		notTrashed = strconv.Itoa(rep.NotTrashed)
	}
	return fmt.Sprintf("candidates (trashed lines) %d | planned-only (restored only if trashed) %d, of which not in trash: %s | listed but not in logs (NOT touched) %d | already restored %d | restored %d | failed %d | interrupted %v",
		rep.Candidates, rep.PlannedOnly, notTrashed, rep.NotInLog, rep.AlreadyRestored, rep.Restored, rep.Failed, rep.Interrupted)
}

// runNLMVerifyLog checks the batch logs against nlm_notebooks. No Drive access:
// the verifier only receives the database-backed Pointers.
func runNLMVerifyLog(ctx context.Context, o *nlmCleanupOpts) error {
	cfg, err := config.Load(resolveConfigPath())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg.Database.PostgresDSN == "" {
		return fmt.Errorf("postgres DSN not configured; set GOCLAW_POSTGRES_DSN")
	}
	db, err := sql.Open("pgx", cfg.Database.PostgresDSN)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer db.Close()
	fmt.Printf("nlm-cleanup verify-log | database: %s | log dir %s\n", describeDSN(cfg.Database.PostgresDSN), o.VerifyLog)
	res, err := nlmcleanup.VerifyLog(ctx, nlmcleanup.DBPointers{DB: db}, o.VerifyLog)
	fmt.Printf("ids in batch logs %d | referenced by nlm_notebooks %d\n", res.Scanned, len(res.Conflicts))
	if len(res.Conflicts) > 0 {
		fmt.Printf("CONFLICT: %s\n  restore them from the Drive trash (--untrash-from-log), the service points at them.\n", strings.Join(res.Conflicts, ","))
		if p, werr := nlmcleanup.WriteConflictIDs(o.VerifyLog, res.Conflicts); werr != nil {
			fmt.Printf("could not write the conflict ids file: %v\n", werr)
		} else {
			fmt.Printf("conflict ids written to %s\n  restore only these: --untrash-from-log %s --only-ids-file %s [--apply]\n", p, o.VerifyLog, p)
		}
	}
	return err
}

// runNLMInspect reports where each nlm_notebooks doc lives. Drive access is
// GET-only (GetInfo, FindFolderPath); nothing is listed, exported or written.
func runNLMInspect(ctx context.Context, o *nlmCleanupOpts) error {
	cfg, err := config.Load(resolveConfigPath())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg.Database.PostgresDSN == "" {
		return fmt.Errorf("postgres DSN not configured; set GOCLAW_POSTGRES_DSN")
	}
	db, err := sql.Open("pgx", cfg.Database.PostgresDSN)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := strings.TrimSpace(o.Root)
	if root == "" {
		root = strings.TrimSpace(os.Getenv("GOCLAW_NLM_DRIVE_ROOT"))
	}
	if root == "" {
		root = "goclaw-memory"
	}
	fmt.Printf("nlm-cleanup inspect-pointers (GET only) | database: %s | root %s | tenant folder %s | rps %.1f\n",
		describeDSN(cfg.Database.PostgresDSN), root, nlmdoc.SanitizePathSegment(o.TenantSlug), o.RPS)
	rows, err := nlmcleanup.ListPointerRows(ctx, db)
	if err != nil {
		return err
	}
	drive := nlmcleanup.NewDriveClient(nlmdoc.NewRcloneTokenSource(strings.TrimSpace(os.Getenv("GOCLAW_NLM_RCLONE_REMOTE"))), nil)
	listed, found, err := drive.FindFolderPath(ctx, []string{root, nlmdoc.SanitizePathSegment(o.TenantSlug), "user"})
	if err != nil {
		return err
	}
	if !found {
		fmt.Println("listed user folder: not found (every doc is reported as outside it)")
		listed = ""
	}
	res := nlmcleanup.InspectPointers(ctx, nlmcleanup.RateLimitedInspector(drive, o.RPS), rows, listed)
	fmt.Print(nlmcleanup.FormatInspect(res))
	return ctx.Err()
}

func runNLMCleanup(ctx context.Context, o *nlmCleanupOpts) error {
	if o.InspectPointers {
		return runNLMInspect(ctx, o)
	}
	if strings.TrimSpace(o.VerifyLog) != "" {
		return runNLMVerifyLog(ctx, o)
	}
	if strings.TrimSpace(o.UntrashFromLog) != "" {
		return runNLMUntrash(ctx, o)
	}
	cfg, err := config.Load(resolveConfigPath())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg.Database.PostgresDSN == "" {
		return fmt.Errorf("postgres DSN not configured; set GOCLAW_POSTGRES_DSN")
	}
	db, err := sql.Open("pgx", cfg.Database.PostgresDSN)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	var createdBefore time.Time
	if strings.TrimSpace(o.CreatedBefore) != "" {
		if createdBefore, err = parseCreatedBefore(o.CreatedBefore); err != nil {
			return err
		}
	}
	fmt.Printf("database: %s\n", describeDSN(cfg.Database.PostgresDSN))

	exclude, err := nlmcleanup.LoadExclusions(ctx, db)
	if err != nil {
		return err
	}

	root := strings.TrimSpace(o.Root)
	if root == "" {
		root = strings.TrimSpace(os.Getenv("GOCLAW_NLM_DRIVE_ROOT"))
	}
	if root == "" {
		root = "goclaw-memory"
	}

	tokens := nlmdoc.NewRcloneTokenSource(strings.TrimSpace(os.Getenv("GOCLAW_NLM_RCLONE_REMOTE")))
	drive := nlmcleanup.NewDriveClient(tokens, nil)

	mode := "DRY-RUN (no writes)"
	if o.Apply {
		mode = "APPLY (move to trash)"
	}
	fmt.Printf("nlm-cleanup %s | folder %s/%s/user | scopes %s | exclusions %d | content-check %s\n",
		mode, root, nlmdoc.SanitizePathSegment(o.TenantSlug), strings.Join(o.ScopeID8s, ","), len(exclude), o.ContentCheck)

	rep, runErr := nlmcleanup.New(drive, nlmcleanup.Config{
		FolderPath:            []string{root, nlmdoc.SanitizePathSegment(o.TenantSlug), "user"},
		ScopeID8s:             o.ScopeID8s,
		Exclude:               exclude,
		Pointers:              nlmcleanup.DBPointers{DB: db},
		CreatedBefore:         createdBefore,
		AllowNoPointerOverlap: o.AllowNoPointerOverlap,
		Apply:                 o.Apply,
		ContentCheck:          o.ContentCheck,
		SamplePerScope:        o.SamplePerScope,
		BatchSize:             o.BatchSize,
		MaxTrash:              o.MaxTrash,
		RPS:                   o.RPS,
		LogDir:                o.LogDir,
	}).Run(ctx)

	printCleanupReport(rep, o)
	return runErr
}

func printCleanupReport(r nlmcleanup.Report, o *nlmCleanupOpts) {
	fmt.Printf("listed %d | matched %d | trashed %d | batches %d | interrupted %v\n",
		r.Listed, r.Matched, r.Trashed, r.Batches, r.Interrupted)
	fmt.Println("by scope:")
	for _, k := range sortedKeys(r.ByScope) {
		fmt.Printf("  %-10s %d\n", k, r.ByScope[k])
	}
	fmt.Println("by created day:")
	for _, k := range sortedKeys(r.ByDay) {
		fmt.Printf("  %s  %d\n", k, r.ByDay[k])
	}
	fmt.Println("skipped (kept) by reason:")
	for _, k := range sortedKeys(r.Skipped) {
		fmt.Printf("  %-24s %d\n", k, r.Skipped[k])
	}
	fmt.Printf("pointer docs found in the listing (any scope): %d | user-kind pointers in the database: %d (apply requires these to be equal and non-zero)\n", r.PointerDocsListed, r.UserPointers)
	for _, k := range []string{nlmcleanup.SkipNameNoDash, nlmcleanup.SkipModified} {
		if s := r.SkipSample[k]; s != nil {
			fmt.Printf("  kept-class sample %-22s checked %d | blank %d | NOT blank %d | errors %d | byte lengths:", k, s.Checked, s.Blank, s.NotBlank, s.Errors)
			for _, l := range sortedKeys(s.Lens) {
				fmt.Printf(" %s=%d", l, s.Lens[l])
			}
			fmt.Println("  (never trashed; informational)")
		}
	}
	for _, k := range sortedKeys(r.Skipped) {
		d := r.SkipDetail[k]
		if d == nil {
			continue
		}
		fmt.Printf("  %-22s %d | referenced by pointer %d | created %s .. %s | title shapes:", k, d.Count, d.Pointer, fmtDay(d.First), fmtDay(d.Last))
		for _, s := range sortedKeys(d.Shapes) {
			fmt.Printf(" %s=%d", s, d.Shapes[s])
		}
		fmt.Println()
	}
	fmt.Printf("kept as the oldest doc of their title (never touched; the service adopts these): %d\n", r.KeptOldest)
	if len(r.ExportLen) > 0 {
		fmt.Println("export byte-length distribution (lengths only; 0 bytes is treated as an error, a blank Doc is at least a 3-byte BOM):")
		for _, k := range sortedKeys(r.ExportLen) {
			fmt.Printf("  %-6s %d\n", k, r.ExportLen[k])
		}
	}
	if len(r.Conflicts) > 0 {
		fmt.Printf("CONFLICT: %d trashed doc(s) are referenced by nlm_notebooks: %s\n", len(r.Conflicts), strings.Join(r.Conflicts, ","))
		if r.ConflictsFile != "" {
			fmt.Printf("  ids written to %s; restore only these: --untrash-from-log %s --only-ids-file %s [--apply]\n", r.ConflictsFile, o.LogDir, r.ConflictsFile)
		} else {
			fmt.Println("  restore them from the Drive trash by id (see the batch logs).")
		}
	}
	if !o.Apply {
		fmt.Printf("sample content check: %d exported, %d NOT blank\n", r.SampleChecked, r.SampleNonEmpty)
	}
	e := r.Estimate
	fmt.Printf("apply estimate at %.1f Drive req/s: %d find + %d list + %d files.get + %d export + %d trash calls ≈ %s (plus %d database pointer queries)\n",
		o.RPS, e.FindCalls, e.ListCalls, e.MetaCalls, e.ExportCalls, e.TrashCalls,
		(time.Duration(e.Seconds) * time.Second).Round(time.Minute), e.DBQueries)
}

func fmtDay(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02")
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
