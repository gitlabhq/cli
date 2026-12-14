package get

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/config/confighelp"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
)

type options struct {
	io     *iostreams.IOStreams
	config func() config.Config

	hostname string
	key      string
}

func NewCmdGet(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		config: f.Config,
		io:     f.IO(),
	}

	cmd := &cobra.Command{
		Use:   "get <key>",
		Short: "Prints the value of a given configuration key.",
		Long: heredoc.Docf(`By default, the lookup order is: environment variables, then the local repository configuration, then the global configuration. Use %[1]s--global%[1]s to read only from the global configuration file, or %[1]s--host%[1]s to read a per-host setting.

		Keys that glab manages for itself, keys that name a program glab runs (%[1]seditor%[1]s, %[1]sbrowser%[1]s, %[1]sglab_pager%[1]s), %[1]shost%[1]s, and per-host keys such as %[1]stoken%[1]s or %[1]sapi_host%[1]s skip the local repository configuration.

		If the key is not set, nothing is printed.
		`, "`"),
		Example: heredoc.Doc(`
  		$ glab config get editor
  		vim

  		$ glab config get glamour_style
  		notty`),
		Args: cobra.ExactArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return confighelp.KeyCompletions(false), cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.complete(args)
			return opts.run()
		},
	}

	fl := cmd.Flags()
	fl.StringVarP(&opts.hostname, "host", "", "", "Get per-host setting.")
	fl.BoolP("global", "g", false, "Read from global config file (~/.config/glab-cli/config.yml).")

	return cmd
}

func (o *options) complete(args []string) {
	o.key = args[0]
}

func (o *options) run() error {
	if err := config.RenamedKeyError(o.key); err != nil {
		return err
	}

	cfg := o.config()

	val, err := cfg.Get(o.hostname, o.key)
	if err != nil {
		return err
	}

	if val != "" {
		o.io.LogInfo(val)
	}
	return nil
}
