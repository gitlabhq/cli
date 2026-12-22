package cisummary

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/summary"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

type options struct {
	io       *iostreams.IOStreams
	baseDirs []string
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{io: f.IO()}

	cmd := &cobra.Command{
		Use:   "ci-summary",
		Short: "Summarize Dependency Firewall activity from the CI log. (BETA)",
		Long: heredoc.Docf(`
			Read %[1]s.gitlab/df/ci-log.json%[1]s and print blocked and flagged packages
			recorded during a %[1]sglab dependency-firewall%[1]s run.

			If GitLab rate limited the checks, the command also reports how often and for how long they were paused, which explains a job whose package manager waited without printing anything.

			The log is read from the current working directory and, when set, from the
			directory in %[1]sGLAB_DF_CI_LOG_DIR%[1]s. Run this command from the same directory
			as the %[1]sglab dependency-firewall%[1]s run that wrote the log, otherwise no
			activity is reported. The job-level proxy sets %[1]sGLAB_DF_CI_LOG_DIR%[1]s, so jobs
			that use it can run this command from any directory.

			The command also prints the warnings the job-level proxy raised while the job ran, such as a registry it could not reach. These warnings never change the exit code.

			To fail a CI/CD job when any package was blocked, run this command as the
			last command in %[1]sscript%[1]s. This catches a block even when a package
			manager continues after a refused download. In %[1]safter_script%[1]s, the
			command prints the report but can't fail the job, because GitLab ignores
			%[1]safter_script%[1]s exit codes.

			%[1]s%[1]s%[1]syaml
			install:
			  variables:
			    GLAB_ENABLE_CI_AUTOLOGIN: "true"
			  script:
			    - glab dependency-firewall npm ci
			    - glab dependency-firewall pip install -r requirements.txt
			    - glab dependency-firewall ci-summary
			%[1]s%[1]s%[1]s

			Entries accumulate across runs, and the command never clears them. A block
			from an earlier run keeps the command exiting with %[1]s3%[1]s until you delete
			%[1]s.gitlab/df/ci-log.json%[1]s.

			| Exit code | Meaning |
			|-----------|---------|
			| %[1]s0%[1]s | No blocked entries in the log (allow-only or warnings). |
			| %[1]s1%[1]s | The log could not be read. |
			| %[1]s3%[1]s | At least one entry in the log is blocked. |
		`, "`") + text.BetaString,
		Example: heredoc.Doc(`
			# Show blocked and flagged packages from the last firewall run
			glab dependency-firewall ci-summary
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Safe: "true",
			"help:environment":  cilog.DirEnv + ": a directory whose .gitlab/df/ci-log.json is read in addition to the working directory's. The job-level proxy sets it.\n",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.complete(); err != nil {
				return err
			}
			return opts.run()
		},
	}

	return cmd
}

func (o *options) complete() error {
	// baseDirs anchor the .gitlab/df/ci-log.json lookup. A firewall run writes its
	// log relative to the directory the package manager ran in, so read it back
	// relative to the current working directory rather than the repository root.
	// The job-level proxy writes under the directory in cilog.DirEnv instead.
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	o.baseDirs = []string{wd}
	if dir := os.Getenv(cilog.DirEnv); dir != "" && dir != wd {
		o.baseDirs = append(o.baseDirs, dir)
	}
	return nil
}

func (o *options) run() error {
	log := cilog.New("")
	for _, dir := range o.baseDirs {
		l, err := cilog.Load(dir)
		if err != nil {
			return cmdutils.WrapError(err, "failed to read Dependency Firewall CI log.")
		}
		for _, e := range l.Entries {
			log.Append(e)
		}
		for _, p := range l.Pauses {
			log.AppendPause(p)
		}
		for _, w := range l.Warnings {
			log.AppendWarning(w)
		}
	}
	// The job-level proxy records nothing for an allowed package, so a job that
	// only paused or warned has no entries, and isn't without activity.
	if len(log.Entries) > 0 || len(log.Pauses) == 0 && len(log.Warnings) == 0 {
		summary.Render(o.io, log.Entries)
	}
	if len(log.Pauses) > 0 {
		o.io.LogErrorf("%s\n", pausesNotice(log.Pauses))
	}
	for _, w := range log.Warnings {
		o.io.LogError(text.SanitizeInline(w))
	}

	for _, e := range log.Entries {
		if e.Verdict == verdict.Blocked {
			return cmdutils.WrapErrorWithCode(cmdutils.SilentError, verdict.BlockedExitCode,
				"Dependency Firewall blocked one or more packages during this run.")
		}
	}
	return nil
}

// pausesNotice explains a job that stalled while GitLab rate limited its
// checks: the job-level proxy's own log isn't in the job log.
func pausesNotice(pauses []cilog.Pause) string {
	var total time.Duration
	var limits []string
	for _, p := range pauses {
		total += time.Duration(p.Seconds) * time.Second
		if p.Limit != "" && !slices.Contains(limits, p.Limit) {
			limits = append(limits, p.Limit)
		}
	}
	times := "once"
	if len(pauses) > 1 {
		times = fmt.Sprintf("%d times", len(pauses))
	}
	var named string
	switch len(limits) {
	case 0:
	case 1:
		named = " (limit " + limits[0] + ")"
	default:
		named = " (limits " + strings.Join(limits, ", ") + ")"
	}
	return fmt.Sprintf("warning: GitLab rate limited Dependency Firewall checks during this job%s, pausing them %s for %s in total. Package downloads waited during each pause. A check that couldn't wait for the limit to reset used the project's unreachable fallback, or was blocked without one; an allow fallback let its package download without a policy check.", named, times, total)
}
