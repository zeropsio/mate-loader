package run

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/zeropsio/mate-loader/internal/record"
)

const (
	scoreBegin = "# >>> mate-loader: commands give memory back first\n"
	scoreEnd   = "# <<< mate-loader\n"
)

// commandScore makes every shell the first choice when the container is out of memory, and what the shell
// runs with it. The agents run their commands in the user's shell, which is zsh. The Mate server and the
// agents are started without a shell, so they stay at 0. Without this score, a command of many small
// processes ends the larger server first. A process that already has a higher score keeps it.
const commandScore = scoreBegin +
	`() { local n; read -r n < /proc/self/oom_score_adj && (( n < 600 )) && print 600 >| /proc/self/oom_score_adj } 2>/dev/null || true
` + scoreEnd

// ensureCommandScore keeps the block in the file that every zsh reads at its start. The rest of the file stays.
func (r *Runner) ensureCommandScore() error {
	p := r.Cfg.ShellEnv
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // no zsh here
	}
	if err != nil {
		return err
	}
	cur := string(b)
	if strings.Contains(cur, commandScore) {
		return nil
	}
	if i := strings.Index(cur, scoreBegin); i >= 0 { // an older release's block
		if j := strings.Index(cur[i:], scoreEnd); j >= 0 {
			cur = cur[:i] + cur[i+j+len(scoreEnd):]
		}
	}
	if cur != "" && !strings.HasSuffix(cur, "\n") {
		cur += "\n"
	}
	return record.WriteAtomic(p, []byte(cur+commandScore), 0o644)
}
