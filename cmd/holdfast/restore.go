package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/cobra"
)

type restoreEvent struct {
	FQDN       string            `json:"fqdn"`
	Kind       string            `json:"kind"`
	CommandID  string            `json:"command_id"`
	Status     string            `json:"status"`
	Finished   time.Time         `json:"finished"`
	TotalFiles int64             `json:"total_files"`
	TotalBytes int64             `json:"total_bytes"`
	Error      string            `json:"error"`
	Detail     map[string]string `json:"detail"`
}

func restoreCmd() *cobra.Command {
	var to, overwrite, msg, toHost, confirm string
	var inPlace, dryRun, wait, fromOffsite, toDatabase bool
	var leaveOut, only []string
	c := &cobra.Command{Use: "restore <agent> <snapshot>", Short: "Restore a snapshot on its agent, or onto another one (--to-host), through the agent (a new root-only directory by default)",
		Long: "Restore a snapshot on its agent, into a new root-only directory by default.\n\nA PostgreSQL job's dump restores as its file into a new directory (the default), into a new database beside the\n" +
			"original (--to-database, named <database>-restore-<date>-<time>), or in place (--in-place --confirm <database>: an\n" +
			"admin's, after a safety dump, in one transaction, where the agent's agent.yaml allows it).",
		Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, a []string) error {
			in := map[string]any{"target": "new", "exclude": leaveOut, "include": only, "dry_run": dryRun, "overwrite": overwrite, "message": msg}
			switch {
			case (inPlace && to != "") || (toDatabase && (inPlace || to != "")):
				return errors.New("give one of --in-place, --to and --to-database")
			case inPlace:
				in["target"], in["confirm"] = "in_place", confirm
			case toDatabase:
				in["target"] = "database"
			case to != "":
				in["target"], in["directory"] = "directory", to
			}
			runsOn := a[0]
			if toHost != "" {
				in["to_host"], runsOn = toHost, toHost
			}
			if fromOffsite {
				in["from_offsite"] = true
			}
			var res struct {
				Command   string    `json:"command"`
				ExpiresAt time.Time `json:"expires_at"`
			}
			raw, err := call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/snapshots/"+url.PathEscape(a[1])+"/restore", in, &res)
			if err != nil {
				return err
			}
			if !wait {
				if asJSON {
					printJSON(raw)
					return nil
				}
				fmt.Printf("restore %s queued for %s; the host must pick it up by %s\nholdfast restores shows its result\n", res.Command, runsOn, res.ExpiresAt.Local().Format("2006-01-02 15:04"))
				if fromOffsite {
					fmt.Printf("%s reads its off-site copy through the gateway, for this restore only\n", runsOn)
				}
				if toHost != "" {
					fmt.Printf("%s may read %s's repository through the gateway until it reports the restore; its root learns %s's repository password\n", toHost, a[0], a[0])
				}
				return nil
			}
			for {
				var evs []json.RawMessage
				if _, err := call("GET", "/api/v1/agents/"+url.PathEscape(runsOn)+"/events?limit=200", nil, &evs); err != nil {
					return err
				}
				for _, rawEv := range evs {
					var ev restoreEvent
					if json.Unmarshal(rawEv, &ev) != nil || ev.Kind != "restore" || ev.CommandID != res.Command {
						continue
					}
					if asJSON {
						printJSON(rawEv)
					} else {
						printRestore(ev)
					}
					if ev.Status != "success" {
						return errors.New("the restore did not succeed")
					}
					return nil
				}
				if time.Now().After(res.ExpiresAt) {
					return errors.New("the restore was not picked up in time")
				}
				time.Sleep(2 * time.Second)
			}
		}}
	c.Flags().StringVar(&to, "to", "", "restore into this directory (the host must allow it)")
	c.Flags().BoolVar(&inPlace, "in-place", false, "restore over the original files, after a safety backup (the host must allow it)")
	c.Flags().StringSliceVar(&leaveOut, "leave-out", nil, "a path to leave out (repeat)")
	c.Flags().StringSliceVar(&only, "only", nil, "restore only this path (repeat)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "only report what would be restored")
	c.Flags().BoolVar(&wait, "wait", false, "wait for the agent's result")
	c.Flags().StringVar(&overwrite, "overwrite", "", "with --in-place or --to, for a file that exists already, restic's choice: always, if-changed, if-newer or never")
	c.Flags().StringVarP(&msg, "message", "m", "", "why, for the audit log")
	c.Flags().StringVar(&toHost, "to-host", "", "admin: restore onto this other agent, which must allow it (agent.yaml restore.allow_other_hosts); it reads this agent's repository through the gateway, for this restore only")
	c.Flags().BoolVar(&fromOffsite, "from-offsite", false, "restore the off-site copy of the snapshot (holdfast offsite copies lists them)")
	c.Flags().BoolVar(&toDatabase, "to-database", false, "PostgreSQL: restore the dump into a new database beside the original, named for you")
	c.Flags().StringVar(&confirm, "confirm", "", "PostgreSQL, with --in-place: the database's name, which the restore replaces")
	c.AddCommand(restorePairCmd())
	return c
}

func restorePairCmd() *cobra.Command {
	var msg string
	var wait bool
	c := &cobra.Command{Use: "pair <agent> <snapshot> <other-snapshot> <path>", Short: "Restore one file from two snapshots, to compare them on the host with diff -u",
		Args: cobra.ExactArgs(4), RunE: func(_ *cobra.Command, a []string) error {
			var res struct {
				Path     string    `json:"path"`
				Commands [2]string `json:"commands"`
			}
			raw, err := call("POST", "/api/v1/agents/"+url.PathEscape(a[0])+"/snapshots/"+url.PathEscape(a[1])+"/restore-pair",
				map[string]any{"path": a[3], "against": a[2], "message": msg}, &res)
			if err != nil {
				return err
			}
			if !wait {
				if asJSON {
					printJSON(raw)
					return nil
				}
				fmt.Printf("both restores are queued (%s, %s); with --wait this prints the diff command once they are done\n", res.Commands[0], res.Commands[1])
				return nil
			}
			q := url.Values{"a": {res.Commands[0]}, "b": {res.Commands[1]}, "path": {res.Path}}
			deadline := time.Now().Add(24 * time.Hour)
			for time.Now().Before(deadline) {
				var st struct {
					Status string `json:"status"`
					Diff   string `json:"diff"`
					Error  string `json:"error"`
				}
				raw, err := call("GET", "/api/v1/agents/"+url.PathEscape(a[0])+"/restore-pair?"+q.Encode(), nil, &st)
				if err != nil {
					return err
				}
				switch st.Status {
				case "done":
					if asJSON {
						printJSON(raw)
					} else {
						fmt.Printf("both versions are on %s, readable by root only. Compare them there:\n  %s\n", a[0], st.Diff)
					}
					return nil
				case "failed":
					return errors.New(st.Error)
				}
				time.Sleep(2 * time.Second)
			}
			return errors.New("the restores were not done in time")
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "why, for the audit log")
	c.Flags().BoolVar(&wait, "wait", false, "wait for both restores, then print the diff command")
	return c
}

func printRestore(ev restoreEvent) {
	fmt.Printf("%s  %s  %s  %s", ev.Finished.Local().Format("2006-01-02 15:04"), ev.FQDN, ev.Status, ev.Detail["target"])
	if d := ev.Detail["directory"]; d != "" {
		fmt.Printf(" into %s", d)
	}
	if db := ev.Detail["database"]; db != "" {
		fmt.Printf(" into database %s on %s", db, ev.Detail["connection"])
	}
	if ev.Detail["dry_run"] == "true" {
		fmt.Print(" (dry run)")
	}
	if t := ev.Detail["tables"]; t != "" {
		fmt.Printf(": %s tables", t)
	} else {
		fmt.Printf(": %s of %d files, %s", ev.Detail["files_restored"], ev.TotalFiles, human(uint64(ev.TotalBytes)))
	}
	if p := ev.Detail["pre_restore"]; p != "" {
		fmt.Printf("; safety backup %.8s", p)
	}
	if ev.Error != "" {
		fmt.Printf("\n    %s", ev.Error)
	}
	fmt.Println()
}

func restoresCmd() *cobra.Command {
	return &cobra.Command{Use: "restores", Short: "Every agent's restores: queued, then finished", RunE: func(*cobra.Command, []string) error {
		var v struct {
			Queued []struct {
				ID, FQDN  string
				CreatedBy string    `json:"created_by"`
				CreatedAt time.Time `json:"created_at"`
			}
			Done []restoreEvent
		}
		raw, err := call("GET", "/api/v1/restores", nil, &v)
		if err != nil {
			return err
		}
		if asJSON {
			printJSON(raw)
			return nil
		}
		for _, q := range v.Queued {
			fmt.Printf("queued  %s  %s  by %s at %s\n", q.ID, q.FQDN, q.CreatedBy, q.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		for _, ev := range v.Done {
			printRestore(ev)
		}
		return nil
	}}
}
