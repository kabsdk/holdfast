package agent

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/kabsdk/holdfast/internal/config"
	"github.com/kabsdk/holdfast/internal/proto"
)

// The agent runs as root, and some of the names the server sends become part of a file's name on the host: a
// command's ID in the state directory, a PostgreSQL connection's name in the credentials directory. The server checks
// every name when it is saved, and the agent checks them again before it uses one, with the same rules. A server that
// is broken or taken over can then not make the agent write or remove a file outside its own directories.

// commandIDRE is a command's ID as the server makes it: a random UUID, in lower case (newID in internal/server).
var commandIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validCommandID(id string) error {
	if !commandIDRE.MatchString(id) {
		return fmt.Errorf("command ID %q is not one the server makes", id)
	}
	return nil
}

// snapshotIDRE is a snapshot's ID as restic makes it, in full or shortened: hex only, so restic can never take it for
// one of its options.
var snapshotIDRE = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

func validSnapshotID(id string) error {
	if !snapshotIDRE.MatchString(id) {
		return fmt.Errorf("%q is not a snapshot ID", id)
	}
	return nil
}

// checkConfig refuses a config with a name the server could not have saved: a job's ID, a PostgreSQL connection's
// name, or what a PostgreSQL job names.
func checkConfig(hc proto.HostConfig) error {
	for _, name := range slices.Sorted(maps.Keys(hc.PostgreSQL)) {
		if err := config.ValidConnectionName(name); err != nil {
			return err
		}
	}
	for _, j := range hc.Jobs {
		if err := config.ValidJobID(j.ID); err != nil {
			return err
		}
		p := j.PostgreSQL
		if p == nil {
			continue
		}
		if err := config.ValidConnectionName(p.Connection); err != nil {
			return fmt.Errorf("job %s: %w", j.ID, err)
		}
		if !p.Globals {
			if err := config.ValidDatabaseName(p.Database); err != nil {
				return fmt.Errorf("job %s: %w", j.ID, err)
			}
		}
	}
	return nil
}

// checkCredentials refuses passwords for a PostgreSQL connection whose name the server could not have saved.
func checkCredentials(c proto.Credentials) error {
	for _, name := range slices.Sorted(maps.Keys(c.PostgreSQL)) {
		if err := config.ValidConnectionName(name); err != nil {
			return err
		}
	}
	return nil
}

// fileIn is the file name in dir, for a name made from something the server sent. It takes one plain file name only,
// so that a name the checks above let through still cannot lead out of dir.
func fileIn(dir, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return "", fmt.Errorf("%q is not a file name", name)
	}
	return filepath.Join(dir, name), nil
}
