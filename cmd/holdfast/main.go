// holdfast is the CLI: a thin client of the /api/v1 API (decision 028). It turns flags into API
// requests and API answers into tables; every check and rule is on the server.
package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

var (
	socketPath string
	asJSON     bool
	// useOffsite sends every command to the off-site copies' API, /api/v1/offsite/ (decision 041): the same
	// commands, on the off-site repositories, their retention, their history and their audit log.
	useOffsite bool
)

func main() {
	if err := newRoot().Execute(); err != nil {
		os.Exit(1)
	}
}

// newRoot builds the command tree. The manual's CLI reference is generated from it (reference.go).
func newRoot() *cobra.Command {
	root := &cobra.Command{Use: "holdfast", Short: "Holdfast command line (a client of the Holdfast API)", SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Name() == "login" || cmd.Name() == "logout" {
				return nil
			}
			var err error
			current, err = resolveTarget(cmd)
			return err
		}}
	root.PersistentFlags().StringVar(&socketPath, "socket", envOr("HOLDFAST_SOCKET", "/run/holdfast/api.sock"), "API socket of holdfast-server (root on the server)")
	root.PersistentFlags().StringVar(&serverURL, "server", os.Getenv("HOLDFAST_SERVER"), "the server's URL, for holdfast login; later commands use the saved login")
	root.PersistentFlags().BoolVar(&asJSON, "json", false, "print the API's JSON answer")
	root.PersistentFlags().BoolVar(&useOffsite, "offsite", false, "act on the off-site copies: their agents, retention, history and audit log")
	root.AddCommand(statusCmd(), hostCmd(), jobCmd(), snapshotCmd(), restoreCmd(), restoresCmd(), searchCmd(), revisionCmd(), auditCmd(), checkCmd(), uiLoginCmd(), notifyCmd(),
		pendingCmd(), prunesCmd(), retentionCmd(), pruneNowCmd(), loginCmd(), logoutCmd(), whoamiCmd(), accessCmd(), settingsCmd(), offsiteCmd(), exportCmd())
	return root
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

/* ---------------- API client ---------------- */

type apiError struct {
	Error    string `json:"error"`
	Problems []struct {
		Path    string `json:"path"`
		Message string `json:"message"`
	} `json:"problems"`
	Storage *storageReport `json:"storage"`
}

// storageReport is the server's storage contract test (decision 029).
type storageReport struct {
	CheckedAt time.Time `json:"checked_at"`
	Findings  []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"findings"`
	ObjectLock string `json:"object_lock"` // reported, not required (decision 041)
}

func (r *storageReport) lines() string {
	var b strings.Builder
	for _, f := range r.Findings {
		b.WriteString("\n  " + f.Code + "  " + f.Message)
	}
	return b.String()
}

// call sends a request and decodes the answer into out. It returns the raw body for --json. With --offsite it goes to
// the off-site copies' API: the same paths, under /api/v1/offsite/.
func call(method, path string, in, out any) ([]byte, error) {
	if useOffsite {
		path = strings.Replace(path, "/api/v1/", "/api/v1/offsite/", 1)
	}
	resp, err := current.do(method, path, in)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e apiError
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg := e.Error
			for _, p := range e.Problems {
				msg += "\n  " + p.Path + ": " + p.Message
			}
			if e.Storage != nil && len(e.Storage.Findings) > 0 {
				msg = "the storage does not meet the contract (docs/storage.md):" + e.Storage.lines()
			}
			return raw, errors.New(msg)
		}
		return raw, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return raw, err
		}
	}
	return raw, nil
}

func printJSON(raw []byte) {
	var v any
	_ = json.Unmarshal(raw, &v)
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func table() *tabwriter.Writer { return tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0) }

func ago(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04")
}

/* ---------------- commands ---------------- */

func statusCmd() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Show the server's state", RunE: func(*cobra.Command, []string) error {
		var st map[string]any
		raw, err := call("GET", "/api/v1/status", nil, &st)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		fmt.Printf("head revision %v · node %v · default zone %v · you are %v\n", st["head_revision"], st["node"], st["default_zone"], st["actor"])
		// The server's own problems, such as its nightly export (decision 040); a host's are on its page.
		ps, _ := st["problems"].([]any)
		for _, p := range ps {
			if m, ok := p.(map[string]any); ok {
				fmt.Printf("%v: %v\n", m["severity"], m["message"])
			}
		}
		return nil
	}}
}

type jobStatus struct {
	LastRunAt      *time.Time `json:"last_run_at"`
	LastStatus     string     `json:"last_status"`
	LastError      string     `json:"last_error"`
	LastSuccessAt  *time.Time `json:"last_success_at"`
	LastSnapshotID string     `json:"last_snapshot_id"`
}

type hostView struct {
	FQDN              string         `json:"fqdn"`
	State             string         `json:"state"`
	Progress          string         `json:"progress"`
	Online            bool           `json:"online"`
	InSync            bool           `json:"in_sync"`
	DesiredRevision   int64          `json:"desired_revision"`
	FirstBackupAt     *time.Time     `json:"first_backup_at"`
	Storage           *storageReport `json:"storage"`
	ResticWarning     string         `json:"restic_warning"`
	AgentTooOld       bool           `json:"agent_too_old"`
	Snapshots         int            `json:"snapshots"`
	NotMadeByHoldfast int            `json:"not_made_by_holdfast"`
	Disappeared       int            `json:"disappeared"`
	ForeignKeys       []string       `json:"foreign_keys"`
	CatalogueError    string         `json:"catalogue_error"`
	Escrow            struct {
		Current   bool       `json:"current"`
		WrittenAt *time.Time `json:"written_at"`
		Error     string     `json:"error"`
	} `json:"escrow"`
	Size *struct {
		Current    int64     `json:"current_bytes"`
		Noncurrent int64     `json:"noncurrent_bytes"`
		Objects    int       `json:"objects"`
		At         time.Time `json:"measured_at"`
	} `json:"size"`
	SizeError       string `json:"size_error"`
	RepoKeyRetiring string `json:"repo_key_retiring"`
	Rotation        *struct {
		RequestedAt time.Time `json:"requested_at"`
		RequestedBy string    `json:"requested_by"`
		Error       string    `json:"error"`
	} `json:"rotation"`
	RemovedAt     *time.Time `json:"removed_at"`
	Deletable     bool       `json:"deletable"`
	DeleteBlocked string     `json:"delete_blocked"`
	Decommission  *struct {
		RequestedBy string     `json:"requested_by"`
		DueAt       time.Time  `json:"due_at"`
		DoneAt      *time.Time `json:"done_at"`
		Objects     int        `json:"objects_deleted"`
		GoneAt      *time.Time `json:"really_gone_at"`
		Error       string     `json:"error"`
	} `json:"decommission"`
	Agent *struct {
		LastSeenAt      *time.Time `json:"last_seen_at"`
		AgentVersion    string     `json:"agent_version"`
		ResticVersion   string     `json:"restic_version"`
		OSID            string     `json:"os_id"`
		OSVersion       string     `json:"os_version"`
		AppliedRevision int64      `json:"applied_revision"`
	} `json:"agent"`
	Jobs []struct {
		ID            string      `json:"id"`
		Paths         []string    `json:"paths"`
		NextRuns      []time.Time `json:"next_runs"`
		LongestGap    string      `json:"longest_gap"`
		WorstCaseLoss string      `json:"worst_case_loss"`
		Status        *jobStatus  `json:"status"`
		Stored        *struct {
			Bytes int64 `json:"bytes"`
		} `json:"stored"`
	} `json:"jobs"`
}

func hostStatus(h hostView) string {
	switch {
	// A retired host's agent was stopped on purpose (spec §3.5): not "offline".
	case h.State == "retired" && h.Decommission != nil && h.Decommission.DoneAt != nil:
		return "decommissioned"
	case h.State == "retired" && h.Decommission != nil:
		return "retired, deleted on " + h.Decommission.DueAt.Local().Format("2006-01-02")
	case h.State == "retired":
		return "retired"
	case h.State == "awaiting_enrollment":
		return "waiting for agent"
	case !h.Online:
		return "agent offline"
	case h.Storage != nil && len(h.Storage.Findings) > 0:
		return "storage check failed"
	case !h.InSync:
		return "config drift"
	}
	return "ok"
}

func hostCmd() *cobra.Command {
	c := &cobra.Command{Use: "agent", Short: "Agents: the machines and pods that back up, each with its own repository"}
	c.AddCommand(connectionCmd())
	c.AddCommand(&cobra.Command{Use: "list", Short: "List agents", RunE: func(*cobra.Command, []string) error {
		var hosts []hostView
		raw, err := call("GET", "/api/v1/agents", nil, &hosts)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		w := table()
		fmt.Fprintln(w, "AGENT\tSTATUS\tPROGRESS\tJOBS\tLAST SEEN")
		for _, h := range hosts {
			seen := "—"
			if h.Agent != nil {
				seen = ago(h.Agent.LastSeenAt)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", h.FQDN, hostStatus(h), h.Progress, len(h.Jobs), seen)
		}
		return w.Flush()
	}})
	c.AddCommand(&cobra.Command{Use: "show <agent>", Short: "Show an agent: its state, drift and jobs", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
		var h hostView
		raw, err := call("GET", "/api/v1/agents/"+url.PathEscape(a[0]), nil, &h)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		fmt.Printf("%s  ·  %s  ·  progress: %s\n", h.FQDN, hostStatus(h), h.Progress)
		if h.Agent != nil {
			fmt.Printf("agent %s · restic %s · %s %s · last seen %s · runs revision %d (current for this host: %d)\n",
				h.Agent.AgentVersion, h.Agent.ResticVersion, h.Agent.OSID, h.Agent.OSVersion, ago(h.Agent.LastSeenAt), h.Agent.AppliedRevision, h.DesiredRevision)
		}
		if h.ResticWarning != "" {
			fmt.Println("warning:", h.ResticWarning)
		}
		if h.AgentTooOld {
			fmt.Println("warning: the agent is older than this server accepts: upgrade holdfast-agent on the host (docs/install.md).\n" +
				"  It backs up on its cached config, and gets no config changes or commands meanwhile.")
		}
		if h.Disappeared > 0 {
			fmt.Printf("ALERT: %d snapshots disappeared from the repository without Holdfast deleting them.\n"+
				"  They can be recovered from S3's old versions until the bucket's lifecycle rule expires them.\n"+
				"  holdfast snapshot list %s --all shows them; holdfast agent acknowledge %s clears this.\n", h.Disappeared, h.FQDN, h.FQDN)
		}
		if len(h.ForeignKeys) > 0 {
			fmt.Printf("ALERT: %d restic passwords were added to the repository outside Holdfast; whoever holds one can read every backup.\n"+
				"  Key IDs: %s. Remove the ones you did not add (restic key remove), then holdfast agent acknowledge %s.\n",
				len(h.ForeignKeys), strings.Join(h.ForeignKeys, ", "), h.FQDN)
		}
		if h.NotMadeByHoldfast > 0 {
			fmt.Printf("warning: %d snapshots in the repository were not made by Holdfast; Holdfast leaves them alone\n", h.NotMadeByHoldfast)
		}
		if h.CatalogueError != "" {
			fmt.Println("warning: the snapshot list could not be read:", h.CatalogueError)
		}
		if h.Storage != nil {
			if len(h.Storage.Findings) == 0 {
				fmt.Printf("storage: every check passed at %s\n", h.Storage.CheckedAt.Local().Format("2006-01-02 15:04"))
			} else {
				fmt.Printf("storage: checks failed at %s (docs/storage.md):%s\n", h.Storage.CheckedAt.Local().Format("2006-01-02 15:04"), h.Storage.lines())
			}
			if h.Storage.ObjectLock != "" {
				fmt.Println("storage: the bucket's Object Lock is", h.Storage.ObjectLock)
			}
		}
		printOperating(h)
		w := table()
		fmt.Fprintln(w, "\nJOB\tLAST STATUS\tLAST SUCCESS\tNEXT RUN\tLONGEST GAP\tWORST-CASE LOSS\tSTORED")
		for _, j := range h.Jobs {
			st, last := "—", "—"
			if j.Status != nil {
				st, last = j.Status.LastStatus, ago(j.Status.LastSuccessAt)
			}
			next := "—"
			if len(j.NextRuns) > 0 {
				next = j.NextRuns[0].Local().Format("2006-01-02 15:04")
			}
			stored := "—" // what the job takes in this site's repository, measured once a day
			if j.Stored != nil {
				stored = sizeOf(j.Stored.Bytes)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, st, last, next, j.LongestGap, j.WorstCaseLoss, stored)
		}
		return w.Flush()
	}})
	var msg string
	addCmd := &cobra.Command{Use: "add <agent>", Short: "Add an agent (a new revision), and get the line that installs and enrolls it; then give it jobs with holdfast job set",
		Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
			var res struct {
				Revision   int64      `json:"revision"`
				Warning    string     `json:"warning"`
				Enrollment enrollment `json:"enrollment"`
			}
			raw, err := call("POST", "/api/v1/agents", map[string]any{"fqdn": a[0], "message": msg}, &res)
			if err != nil {
				return err
			}
			if asJSON {
				printJSON(raw)
				return nil
			}
			fmt.Printf("added %s in revision %d; its storage passed every check\n%s", a[0], res.Revision, res.Enrollment.howTo())
			fmt.Printf("\nthen give it a job, such as:\n  holdfast job set %s system --path /etc --path /home\n", a[0])
			if res.Warning != "" {
				fmt.Println("\nwarning:", res.Warning)
			}
			return nil
		}}
	addCmd.Flags().StringVarP(&msg, "message", "m", "", "revision message")
	c.AddCommand(addCmd)
	c.AddCommand(&cobra.Command{Use: "acknowledge <agent>", Short: "Clear the red alerts for changes made outside Holdfast, after looking into them", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
		var res struct{ Snapshots, Keys int }
		raw, err := call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/acknowledge", nil, &res)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		fmt.Printf("acknowledged on %s: %d disappeared snapshots (their record stays), %d repository keys added outside Holdfast (now accepted)\n", a[0], res.Snapshots, res.Keys)
		return nil
	}})
	var removeMsg string
	removeHost := &cobra.Command{Use: "remove <agent>", Short: "Remove an agent (a new revision): it stops backing up, its repository stays; adding it again brings it back",
		Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
			var res struct {
				Revision int64 `json:"revision"`
			}
			raw, err := call("DELETE", "/api/v1/agents/"+url.PathEscape(a[0]), map[string]any{"message": removeMsg}, &res)
			if err != nil {
				return err
			}
			if asJSON {
				printJSON(raw)
				return nil
			}
			fmt.Printf("removed in revision %d. Its agent gets an empty config and stops backing up; the host is then retired.\n"+
				"Its repository and snapshots stay, and its agent's certificate stops working.\n", res.Revision)
			return nil
		}}
	removeHost.Flags().StringVarP(&removeMsg, "message", "m", "", "revision message")
	c.AddCommand(removeHost)
	c.AddCommand(hostOperatingCmds()...)
	c.AddCommand(hostImportCmd())
	c.AddCommand(&cobra.Command{Use: "enroll-code <agent>", Short: "Issue a new 15-minute enrollment code (revokes the open one)", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
		var e enrollment
		raw, err := call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/enrollment-code", nil, &e)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		fmt.Print(e.howTo())
		return nil
	}})
	c.AddCommand(&cobra.Command{Use: "events <agent>", Short: "Recent runs on an agent", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
		var evs []eventRow
		raw, err := call("GET", "/api/v1/agents/"+url.PathEscape(a[0])+"/events", nil, &evs)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		w := table()
		fmt.Fprintln(w, "FINISHED\tKIND\tJOB\tSTATUS\tSNAPSHOT\tBY\tDETAIL")
		newest := slices.IndexFunc(evs, func(e eventRow) bool { return e.Kind == "check" && e.Status != "interrupted" })
		for i, e := range evs {
			id := e.SnapshotID
			if len(id) > 8 {
				id = id[:8]
			}
			job, detail, by := e.JobID, e.Error, cmp.Or(e.InitiatedBy, "schedule")
			if e.Kind == "check" {
				// A check is of the repository: its structure, and the part of the data it read (spec §3.4a). A failed
				// one says in a few words what it found and what comes next; restic's own output is in --json
				// (decision 060).
				job = "the repository"
				switch {
				case e.Status == "failed":
					detail = checkFailedText(e.Detail, e.Error, i == newest)
				case detail == "":
					detail = checkedText(e.Detail["read_data_subset"])
				}
				if e.Detail["retry"] != "" {
					by = "retry"
				}
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Finished.Local().Format("2006-01-02 15:04:05"), e.Kind, job, e.Status, id, by, detail)
		}
		return w.Flush()
	}})
	c.AddCommand(hostDaysCmd())
	c.AddCommand(hostSlotsCmd())
	return c
}

// hostDaysCmd is the host page's strip of days: each job's backups on each of the last days, the worst one marked.
func hostDaysCmd() *cobra.Command {
	var days int
	var zone string
	cmd := &cobra.Command{Use: "days <agent>", Short: "Each job's backups on each of the last days (the agent page's squares)", Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, a []string) error {
			if zone == "" {
				zone = localZone()
			}
			var hd struct {
				Zone, From, To string
				Jobs           []struct {
					JobID string `json:"job_id"`
					Days  []struct {
						Date   string
						Runs   int
						Worst  string
						Before bool
					}
				}
			}
			raw, err := call("GET", "/api/v1/agents/"+url.PathEscape(a[0])+"/days?days="+strconv.Itoa(days)+"&tz="+url.QueryEscape(zone), nil, &hd)
			if err != nil {
				return err
			}
			if asJSON {
				printJSON(raw)
				return nil
			}
			fmt.Printf("%s to %s (%s): + backed up, ! incomplete, x failed, . no run, - before the job's first backup\n", hd.From, hd.To, hd.Zone)
			w := table()
			fmt.Fprintln(w, "JOB\tDAYS\tBACKUPS")
			mark := map[string]string{"success": "+", "warning": "!", "failed": "x", "": "."}
			for _, j := range hd.Jobs {
				var line strings.Builder
				runs := 0
				for _, d := range j.Days {
					if d.Before {
						line.WriteString("-")
					} else {
						line.WriteString(mark[d.Worst])
					}
					runs += d.Runs
				}
				fmt.Fprintf(w, "%s\t%s\t%d\n", j.JobID, line.String(), runs)
			}
			return w.Flush()
		}}
	cmd.Flags().IntVar(&days, "days", 14, "how many days, today included, up to 92")
	cmd.Flags().StringVar(&zone, "tz", "", "the time zone the days are in, such as Europe/Copenhagen (default: this machine's)")
	return cmd
}

// hostSlotsCmd is the agent page's last backups: each job's last slots, as its schedule called for them, and how each
// went.
func hostSlotsCmd() *cobra.Command {
	var n int
	cmd := &cobra.Command{Use: "slots <agent>", Short: "Each job's last backups, a slot each as its schedule called for them (the agent page's squares)", Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, a []string) error {
			var hs struct {
				Jobs []struct {
					JobID string `json:"job_id"`
					Slots []struct {
						At         time.Time
						State      string
						SnapshotID string `json:"snapshot_id"`
					}
				}
			}
			raw, err := call("GET", "/api/v1/agents/"+url.PathEscape(a[0])+"/slots?count="+strconv.Itoa(n), nil, &hs)
			if err != nil {
				return err
			}
			if asJSON {
				printJSON(raw)
				return nil
			}
			fmt.Println("Oldest first: + backed up, ! incomplete, x failed, o missed, s skipped, . due, - before the job's first backup")
			w := table()
			fmt.Fprintln(w, "JOB\tSLOTS\tNEWEST\tSNAPSHOT")
			mark := map[string]string{"success": "+", "warning": "!", "failed": "x", "missed": "o", "skipped": "s", "due": ".", "before": "-"}
			for _, j := range hs.Jobs {
				var line strings.Builder
				for _, sl := range j.Slots {
					line.WriteString(mark[sl.State])
				}
				newest, snap := "-", "-"
				if k := len(j.Slots); k > 0 {
					newest = j.Slots[k-1].At.Local().Format("2006-01-02 15:04") + " " + j.Slots[k-1].State
					for i := k - 1; i >= 0; i-- {
						if j.Slots[i].SnapshotID != "" {
							snap = j.Slots[i].SnapshotID[:min(8, len(j.Slots[i].SnapshotID))]
							break
						}
					}
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", j.JobID, line.String(), newest, snap)
			}
			return w.Flush()
		}}
	cmd.Flags().IntVar(&n, "count", 7, "how many slots per job, the newest last, up to 30")
	return cmd
}

// eventRow is one of an agent's recent runs, as holdfast agent events prints it.
type eventRow struct {
	Kind        string            `json:"kind"`
	JobID       string            `json:"job_id"`
	Status      string            `json:"status"`
	SnapshotID  string            `json:"snapshot_id"`
	Error       string            `json:"error"`
	InitiatedBy string            `json:"initiated_by"`
	Finished    time.Time         `json:"finished"`
	Detail      map[string]string `json:"detail"`
}

// checkFailedText says in a few words what a failed check found, from the reason the agent gives, and, for the newest
// check, what comes next: a retry or the daily check, after the backup it waits for (decision 060). restic's own output
// is in --json.
func checkFailedText(d map[string]string, errText string, newest bool) string {
	found := ""
	switch d["reason"] {
	case "locked":
		found = "locked by another restic"
	case "damaged":
		found = "damaged data"
		if n, m, ok := strings.Cut(d["read_data_subset"], "/"); ok {
			found = fmt.Sprintf("damaged data in part %s of %s", n, m)
		}
	case "timeout":
		found = "ran out of time"
	case "killed":
		found = "restic was killed"
	case "error":
		found = "restic failed"
	default: // an agent from before decision 060 says no reason
		found, _, _ = strings.Cut(errText, "\n")
	}
	next, err := time.Parse(time.RFC3339, d["next_check"])
	if !newest || err != nil {
		return found
	}
	what, at := "next check", next.Local().Format("15:04")
	if d["next_is_retry"] == "true" {
		what = "retry"
	}
	if y, m, day := next.Local().Date(); y != time.Now().Year() || m != time.Now().Month() || day != time.Now().Day() {
		at = next.Local().Format("2006-01-02 15:04")
	}
	return fmt.Sprintf("%s · %s after the %s backup", found, what, at)
}

// checkedText says what a check read, from its read_data_subset, n/cycle: the repository's structure, and that part of
// its data. An agent that does not say which part read one of the cycle's.
func checkedText(subset string) string {
	n, cycle, ok := strings.Cut(subset, "/")
	if !ok {
		return "its structure, and a part of the data"
	}
	return fmt.Sprintf("its structure, and data part %s of %s (all of it is read every %s days)", n, cycle, cycle)
}

// localZone is this machine's time zone by name, which the server can load: $TZ, else /etc/localtime's link into the
// zone database, else none, and the server uses its own.
func localZone() string {
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); tz != "" && !strings.HasPrefix(tz, "/") {
		return tz
	}
	if p, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(p, "zoneinfo/"); i >= 0 {
			return p[i+len("zoneinfo/"):]
		}
	}
	return ""
}

// jobFlags turn command-line flags into a job document. The server validates it.
type jobFlags struct {
	id, every, from, at, zone                  string
	daily, weekly, paths, excludes             []string
	spread                                     int
	noSpread                                   bool
	within, hourly, dly, wkly, monthly, yearly string
	keepLast                                   int
	accept                                     []string
	limitUpload                                int
	// A PostgreSQL job (decision 055): a connection of the agent, and a database or its globals.
	connection string
	databases  []string
	globals    bool
}

// pgTargets are the PostgreSQL jobs the flags ask for, by job ID: one per --database, named after it, and "roles" for
// --globals. Empty: the flags name no PostgreSQL job.
func (f *jobFlags) pgTargets(c *cobra.Command) (map[string]map[string]any, error) {
	if !c.Flags().Changed("connection") && !c.Flags().Changed("database") && !c.Flags().Changed("globals") {
		return nil, nil
	}
	if f.connection == "" {
		return nil, errors.New("a PostgreSQL job names its --connection")
	}
	if len(f.paths) > 0 || len(f.excludes) > 0 {
		return nil, errors.New("a PostgreSQL job backs up a --database or the --globals, not paths")
	}
	out := map[string]map[string]any{}
	add := func(id string, job map[string]any) error {
		if _, dup := out[id]; dup {
			return fmt.Errorf("two jobs would be named %s: make them one at a time, each with its own job ID (holdfast job set <agent> <job> --database …)", id)
		}
		out[id] = job
		return nil
	}
	for _, db := range f.databases {
		if err := add(pgJobID(db), map[string]any{"connection": f.connection, "database": db}); err != nil {
			return nil, err
		}
	}
	if f.globals {
		if err := add("roles", map[string]any{"connection": f.connection, "globals": true}); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errors.New("give a --database (repeat for several), or --globals")
	}
	return out, nil
}

// pgJobID is the job ID a database's job gets when the command names none: the database's name in lower case, with
// each character a job ID cannot hold, such as _, as a hyphen (My_DB: my-db).
func pgJobID(db string) string {
	b := []byte(strings.ToLower(db))
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			b[i] = '-'
		}
	}
	id := strings.Trim(string(b), "-")
	if len(id) > 63 {
		id = strings.TrimRight(id[:63], "-")
	}
	return id
}

// finding is one check that fired (spec §4.5).
type finding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// printFindings shows the checks that fired on a saved or checked job, marking the accepted warnings.
func printFindings(fs []finding, accepted []string) {
	for _, f := range fs {
		sev := f.Severity
		if sev == "warning" && slices.Contains(accepted, f.Code) {
			sev = "accepted warning"
		}
		fmt.Printf("  %s  %s: %s\n", f.Code, sev, f.Message)
	}
}

func (f *jobFlags) register(c *cobra.Command) {
	c.Flags().StringSliceVar(&f.paths, "path", nil, "path to back up (repeat)")
	c.Flags().StringSliceVar(&f.excludes, "exclude", nil, "restic exclude pattern (repeat)")
	c.Flags().StringSliceVar(&f.daily, "daily", nil, "daily at these times, such as 02:00,14:00")
	c.Flags().StringVar(&f.every, "every", "", "every N minutes or hours, such as 30m or 4h")
	c.Flags().StringVar(&f.from, "from", "00:00", "with --every: the start time each day")
	c.Flags().StringSliceVar(&f.weekly, "weekly", nil, "weekly on these days, such as mon,thu (with --at)")
	c.Flags().StringVar(&f.at, "at", "", "with --weekly: the time")
	c.Flags().IntVar(&f.spread, "spread", 0, "random start spread in minutes")
	c.Flags().BoolVar(&f.noSpread, "no-spread", false, "turn the spread off (the number is kept)")
	c.Flags().StringVar(&f.zone, "zone", "", "IANA time zone (default: the server's default zone)")
	c.Flags().StringVar(&f.within, "keep-within", "", "keep every backup for this long, such as 7d")
	c.Flags().StringVar(&f.hourly, "keep-hourly", "", "keep one per hour for this long, such as 48h")
	c.Flags().StringVar(&f.dly, "keep-daily", "", "keep one per day for this long, such as 14d")
	c.Flags().StringVar(&f.wkly, "keep-weekly", "", "keep one per week for this long, such as 8w")
	c.Flags().StringVar(&f.monthly, "keep-monthly", "", "keep one per month for this long, such as 12mo")
	c.Flags().StringVar(&f.yearly, "keep-yearly", "", "keep one per year for this long, such as 3y")
	c.Flags().IntVar(&f.keepLast, "keep-last", 3, "always keep the newest N")
	c.Flags().StringSliceVar(&f.accept, "accept", nil, "accept these warning codes, such as R102,R104 (errors cannot be accepted)")
	c.Flags().IntVar(&f.limitUpload, "limit-upload", 0, "cap the backup's upload, in KiB/s (restic --limit-upload); 0 for none")
	c.Flags().StringVar(&f.connection, "connection", "", "PostgreSQL: the agent's connection (holdfast agent connection list)")
	c.Flags().StringSliceVar(&f.databases, "database", nil, "PostgreSQL: the database to back up; repeat, without a job ID, for a job each")
	c.Flags().BoolVar(&f.globals, "globals", false, "PostgreSQL: back up the roles and other globals (pg_dumpall --globals-only), as the job roles without a job ID")
}

func window(s string) (map[string]any, error) {
	if s == "" {
		return nil, nil
	}
	// "mo" first, so 12mo is months; a bare "m" is refused because it could mean minutes or months.
	for _, u := range []struct{ suffix, unit string }{{"mo", "months"}, {"h", "hours"}, {"d", "days"}, {"w", "weeks"}, {"y", "years"}} {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			if n, err := strconv.Atoi(num); err == nil {
				return map[string]any{"n": n, "unit": u.unit}, nil
			}
		}
	}
	return nil, fmt.Errorf("retention window %q: use a number and h, d, w, mo or y, such as 14d or 12mo", s)
}

// job is the part of a job the flags give: the server takes the rest from the job as it is, or from the default job for
// a new one. A schedule form (--daily, --every, --weekly) replaces the schedule's form; --spread,
// --no-spread and --zone change only themselves; any --keep-* flag replaces the whole retention.
func (f *jobFlags) job(c *cobra.Command) (map[string]any, error) {
	changed := func(names ...string) bool {
		for _, n := range names {
			if c.Flags().Changed(n) {
				return true
			}
		}
		return false
	}
	j := map[string]any{}
	if changed("path") {
		j["paths"] = f.paths
	}
	if changed("exclude") {
		j["excludes"] = f.excludes
	}
	if changed("limit-upload") {
		j["limit_upload_kib"] = f.limitUpload
	}
	sch := map[string]any{}
	forms := 0
	if len(f.daily) > 0 {
		sch["daily"] = map[string]any{"times": f.daily}
		forms++
	}
	if f.every != "" {
		unit := "hours"
		num := strings.TrimSuffix(f.every, "h")
		if strings.HasSuffix(f.every, "m") {
			unit, num = "minutes", strings.TrimSuffix(f.every, "m")
		}
		n, err := strconv.Atoi(num)
		if err != nil {
			return nil, fmt.Errorf("--every %q: use a number and m or h, such as 30m or 4h", f.every)
		}
		sch["every"] = map[string]any{"n": n, "unit": unit, "from": f.from}
		forms++
	}
	if len(f.weekly) > 0 {
		sch["weekly"] = map[string]any{"days": f.weekly, "at": f.at}
		forms++
	}
	if forms > 1 {
		return nil, errors.New("give one schedule: --daily, --every or --weekly")
	}
	if changed("spread", "no-spread") {
		sch["spread"] = map[string]any{"enabled": f.spread > 0 && !f.noSpread, "minutes": f.spread}
	}
	if f.zone != "" {
		sch["zone"] = f.zone
	}
	if len(sch) > 0 {
		j["schedule"] = sch
	}
	if changed("keep-within", "keep-hourly", "keep-daily", "keep-weekly", "keep-monthly", "keep-yearly", "keep-last") {
		ret := map[string]any{"keep_last": f.keepLast}
		for name, v := range map[string]string{"within": f.within, "hourly": f.hourly, "daily": f.dly, "weekly": f.wkly, "monthly": f.monthly, "yearly": f.yearly} {
			w, err := window(v)
			if err != nil {
				return nil, err
			}
			if w != nil {
				ret[name] = w
			}
		}
		j["retention"] = ret
	}
	return j, nil
}

func jobCmd() *cobra.Command {
	c := &cobra.Command{Use: "job", Short: "Jobs"}
	var f jobFlags
	var msg string
	var base int64
	set := &cobra.Command{Use: "set <agent> [<job>]", Short: "Create or change a job (a new revision): a new job takes what you do not give from the default job, an existing one keeps its own",
		Long: "Create or change a job, as a new revision.\n\nA new job needs --path, or a PostgreSQL --connection and a --database or --globals; the rest comes\n" +
			"from the default job unless you give it: daily at 02:00 with a 20-minute spread; one backup per day for 14 days,\n" +
			"per week for 8 weeks, per month for 12 months and per year for 3 years; always the newest 3. An existing job keeps\n" +
			"what you do not give: --daily, --every or --weekly replace its schedule, any --keep-* flag replaces its whole\n" +
			"retention.\n\nWithout a job ID, --database (repeated) and --globals make a PostgreSQL job each, named after its database\n" +
			"(in lower case, with _ and other characters a job ID cannot hold as -), and roles for the globals, all with the same\n" +
			"schedule and retention, saved as one revision.",
		Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, a []string) error {
			job, err := f.job(cmd)
			if err != nil {
				return err
			}
			pg, err := f.pgTargets(cmd)
			if err != nil {
				return err
			}
			in := map[string]any{"message": msg, "accept": f.accept}
			if cmd.Flags().Changed("base") {
				in["base_revision"] = base
			}
			var res struct {
				Revision int64     `json:"revision"`
				Findings []finding `json:"findings"`
				Accepted []string  `json:"accepted_codes"`
			}
			var raw []byte
			switch {
			case len(a) == 1 && len(pg) == 0:
				return errors.New("give the job's ID; only PostgreSQL jobs (--database, --globals) are named after what they back up")
			case len(a) == 1:
				jobs := map[string]any{}
				for id, p := range pg {
					j := map[string]any{"engine": "postgresql", "postgresql": p}
					for k, v := range job {
						j[k] = v
					}
					jobs[id] = j
				}
				in["jobs"] = jobs
				raw, err = call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/jobs", in, &res)
			default:
				if len(pg) > 1 {
					return errors.New("one job backs up one database: leave out the job ID to make a job for each")
				}
				for _, p := range pg {
					job["engine"], job["postgresql"] = "postgresql", p
				}
				in["job"] = job
				raw, err = call("PUT", "/api/v1/agents/"+url.PathEscape(a[0])+"/jobs/"+url.PathEscape(a[1]), in, &res)
			}
			if err != nil {
				return err
			}
			if asJSON {
				printJSON(raw)
				return nil
			}
			fmt.Printf("saved as revision %d\n", res.Revision)
			printFindings(res.Findings, res.Accepted)
			return nil
		}}
	set.Flags().StringVarP(&msg, "message", "m", "", "revision message")
	set.Flags().Int64Var(&base, "base", 0, "refuse the save if the newest revision is not this one")
	f.register(set)
	c.AddCommand(set)
	var cf jobFlags
	check := &cobra.Command{Use: "check <agent> <job>", Short: "Run the checks on a job without saving it; the flags are those of job set", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, a []string) error {
		job, err := cf.job(cmd)
		if err != nil {
			return err
		}
		pg, err := cf.pgTargets(cmd)
		if err != nil {
			return err
		}
		if len(pg) > 1 {
			return errors.New("check one job at a time: one --database, or --globals")
		}
		for _, p := range pg {
			job["engine"], job["postgresql"] = "postgresql", p
		}
		var res struct {
			Findings []finding `json:"findings"`
			Blocking []finding `json:"blocking"`
			Problems []struct {
				Path    string `json:"path"`
				Message string `json:"message"`
			} `json:"problems"`
			Gets struct {
				LongestGap    string `json:"longest_gap"`
				WorstCaseLoss string `json:"worst_case_loss"`
				StaleAfter    string `json:"stale_after"`
				RestorePoints int    `json:"restore_points"`
				Oldest        string `json:"oldest"`
			} `json:"gets"`
		}
		raw, err := call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/jobs/"+url.PathEscape(a[1])+"/check", map[string]any{"job": job, "accept": cf.accept}, &res)
		if err != nil {
			return err
		}
		refused := len(res.Blocking) > 0 || len(res.Problems) > 0
		if asJSON {
			printJSON(raw)
			if refused {
				return errors.New("job set would refuse this change")
			}
			return nil
		}
		for _, p := range res.Problems {
			fmt.Printf("  %s: %s\n", p.Path, p.Message)
		}
		if g := res.Gets; g.LongestGap != "" {
			fmt.Printf("what you get: about %d restore points, the oldest about %s old; worst-case loss %s; stale alert after %s\n",
				g.RestorePoints, g.Oldest, g.WorstCaseLoss, g.StaleAfter)
		}
		if len(res.Findings) == 0 && len(res.Problems) == 0 {
			fmt.Println("every check passed")
			return nil
		}
		if len(res.Findings) == 0 {
			return errors.New("job set would refuse this change")
		}
		blocked := map[string]bool{}
		for _, b := range res.Blocking {
			blocked[b.Code] = true
		}
		var accepted []string
		for _, f := range res.Findings {
			if f.Severity == "warning" && !blocked[f.Code] {
				accepted = append(accepted, f.Code)
			}
		}
		printFindings(res.Findings, accepted)
		if len(res.Blocking) > 0 {
			return errors.New("job set would refuse this change")
		}
		fmt.Println("job set would save this change")
		return nil
	}}
	cf.register(check)
	c.AddCommand(check, keepLongerCmd())
	var rmMsg string
	remove := &cobra.Command{Use: "remove <agent> <job>", Short: "Remove a job (a new revision); its snapshots stay", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, a []string) error {
		var res struct {
			Revision int64 `json:"revision"`
		}
		raw, err := call("DELETE", "/api/v1/agents/"+url.PathEscape(a[0])+"/jobs/"+url.PathEscape(a[1]), map[string]any{"message": rmMsg}, &res)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		fmt.Printf("removed in revision %d; its snapshots stay, and the daily retention no longer touches them\n", res.Revision)
		return nil
	}}
	remove.Flags().StringVarP(&rmMsg, "message", "m", "", "revision message")
	c.AddCommand(remove)
	c.AddCommand(&cobra.Command{Use: "run <agent> <job>", Short: "Back up now", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, a []string) error {
		var res struct {
			Command string `json:"command"`
		}
		raw, err := call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/jobs/"+url.PathEscape(a[1])+"/run", nil, &res)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		fmt.Printf("queued (command %s); the agent picks it up on its next poll\n", res.Command)
		return nil
	}})
	return c
}

func revisionCmd() *cobra.Command {
	c := &cobra.Command{Use: "revision", Short: "Config history"}
	c.AddCommand(&cobra.Command{Use: "list", Short: "List revisions", RunE: func(*cobra.Command, []string) error {
		var revs []struct {
			Number         int64
			CreatedAt      time.Time `json:"created_at"`
			Actor, Message string
			AcceptedCodes  []string `json:"accepted_codes"`
		}
		raw, err := call("GET", "/api/v1/revisions", nil, &revs)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		w := table()
		fmt.Fprintln(w, "REVISION\tWHEN\tWHO\tACCEPTED\tMESSAGE")
		for _, r := range revs {
			acc := strings.Join(r.AcceptedCodes, ",")
			if acc == "" {
				acc = "—"
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", r.Number, r.CreatedAt.Local().Format("2006-01-02 15:04"), r.Actor, acc, r.Message)
		}
		return w.Flush()
	}})
	c.AddCommand(&cobra.Command{Use: "show <n>", Short: "Show a revision's full config", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, a []string) error {
		raw, err := call("GET", "/api/v1/revisions/"+a[0], nil, nil)
		if err != nil {
			return err
		}
		printJSON(raw)
		return nil
	}})
	c.AddCommand(&cobra.Command{Use: "diff <a> <b>", Short: "Compare two revisions", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, a []string) error {
		var d struct {
			Changes []struct {
				Path     string
				From, To any
			}
		}
		raw, err := call("GET", "/api/v1/revisions/"+a[0]+"/diff/"+a[1], nil, &d)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		for _, ch := range d.Changes {
			switch {
			case ch.From == nil:
				fmt.Printf("+ %s = %v\n", ch.Path, ch.To)
			case ch.To == nil:
				fmt.Printf("- %s = %v\n", ch.Path, ch.From)
			default:
				fmt.Printf("~ %s: %v → %v\n", ch.Path, ch.From, ch.To)
			}
		}
		if len(d.Changes) == 0 {
			fmt.Println("no differences")
		}
		return nil
	}})
	return c
}

func auditCmd() *cobra.Command {
	var host string
	c := &cobra.Command{Use: "audit", Short: "The audit log", RunE: func(*cobra.Command, []string) error {
		var list []struct {
			At                         time.Time
			Actor, Action, FQDN, JobID string
			Revision                   int64
			Detail                     map[string]any
		}
		raw, err := call("GET", "/api/v1/audit?host="+url.QueryEscape(host), nil, &list)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		w := table()
		fmt.Fprintln(w, "WHEN\tWHO\tACTION\tAGENT\tJOB\tDETAIL")
		for _, e := range list {
			d, _ := json.Marshal(e.Detail)
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", e.At.Local().Format("2006-01-02 15:04:05"), e.Actor, e.Action, e.FQDN, e.JobID, d)
		}
		return w.Flush()
	}}
	c.Flags().StringVar(&host, "host", "", "only this agent")
	return c
}

func checkCmd() *cobra.Command {
	return &cobra.Command{Use: "check", Short: "Test every agent's storage now, and ask each agent to check its repository", RunE: func(*cobra.Command, []string) error {
		var res []struct{ FQDN, Status, Error string }
		raw, err := call("POST", "/api/v1/maintenance/check", nil, &res)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		w := table()
		fmt.Fprintln(w, "AGENT\tSTATUS\tERROR")
		for _, r := range res {
			fmt.Fprintf(w, "%s\t%s\t%s\n", r.FQDN, r.Status, r.Error)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		fmt.Println("\neach agent runs the repository check next; its result appears in holdfast agent events <agent>")
		return nil
	}}
}
