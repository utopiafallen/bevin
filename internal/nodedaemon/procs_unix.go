//go:build !windows

package nodedaemon

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

var pidDirRE = regexp.MustCompile(`^\d+$`)

// listProcs walks /proc (linux). The status capability degrades gracefully
// on a platform without /proc (an empty list — the agent sees it).
func listProcs(filter string) []nodeproto.Proc {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []nodeproto.Proc
	lf := strings.ToLower(filter)
	for _, e := range entries {
		if !pidDirRE.MatchString(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// stat: "pid (comm) state ..." — comm may contain spaces, so take
		// the text between the first space and the LAST ')'.
		s := string(b)
		lt := strings.IndexByte(s, ' ')
		gt := strings.LastIndexByte(s, ')')
		if lt < 0 || gt <= lt {
			continue
		}
		comm := strings.TrimSpace(string(b[lt+1 : gt]))
		if filter != "" && !strings.Contains(strings.ToLower(comm), lf) {
			continue
		}
		pid, _ := strconv.Atoi(e.Name())
		out = append(out, nodeproto.Proc{PID: pid, Name: comm})
	}
	return out
}
