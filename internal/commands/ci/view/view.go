package view

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/gdamore/tcell/v2"
	"github.com/lunixbochs/vtclean"
	"github.com/mattn/go-runewidth"
	"github.com/rivo/tview"
	"github.com/spf13/cobra"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/ci/ciutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/utils"
)

type options struct {
	io           *iostreams.IOStreams
	gitlabClient func() (*gitlab.Client, error)
	baseRepo     func() (glrepo.Interface, error)
	config       func() config.Config

	refName       string
	openInBrowser bool
	pipelineID    int64
}

type ViewJobKind int64

const (
	Job ViewJobKind = iota
	Bridge
)

type ViewJob struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	StartedAt    *time.Time `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at"`
	ErasedAt     *time.Time `json:"erased_at"`
	Duration     float64    `json:"duration"`
	Stage        string     `json:"stage"`
	Status       string     `json:"status"`
	AllowFailure bool       `json:"allow_failure"`

	Kind ViewJobKind

	OriginalJob    *gitlab.Job
	OriginalBridge *gitlab.Bridge
}

func ViewJobFromBridge(bridge *gitlab.Bridge) *ViewJob {
	vj := &ViewJob{}
	vj.ID = bridge.ID
	vj.Name = bridge.Name
	vj.Status = bridge.Status
	vj.Stage = bridge.Stage
	vj.StartedAt = bridge.StartedAt
	vj.FinishedAt = bridge.FinishedAt
	vj.ErasedAt = bridge.ErasedAt
	vj.Duration = bridge.Duration
	vj.AllowFailure = bridge.AllowFailure
	vj.OriginalBridge = bridge
	vj.Kind = Bridge
	return vj
}

func ViewJobFromJob(job *gitlab.Job) *ViewJob {
	vj := &ViewJob{}
	vj.ID = job.ID
	vj.Name = job.Name
	vj.Status = job.Status
	vj.Stage = job.Stage
	vj.StartedAt = job.StartedAt
	vj.FinishedAt = job.FinishedAt
	vj.ErasedAt = job.ErasedAt
	vj.Duration = job.Duration
	vj.AllowFailure = job.AllowFailure
	vj.OriginalJob = job
	vj.Kind = Job
	return vj
}

func NewCmdView(f cmdutils.Factory) *cobra.Command {
	opts := options{
		io:           f.IO(),
		gitlabClient: f.GitLabClient,
		baseRepo:     f.BaseRepo,
		config:       f.Config,
	}
	pipelineCIView := &cobra.Command{
		Use:   "view [<branch | tag>]",
		Short: "View, run, retry, and cancel CI/CD pipeline jobs.",
		Long: heredoc.Docf(`Supports viewing, running, tracing, and canceling jobs.

		Use arrow keys to navigate jobs and logs.

		- %[1]sEnter%[1]s to toggle through a job's logs / traces, or display a child pipeline.
		  Trigger jobs are marked with a %[1]s»%[1]s.
		- %[1]sEsc%[1]s or %[1]sq%[1]s to close the logs or trace, or return to the parent pipeline.
		- %[1]sCtrl+R%[1]s, %[1]sCtrl+P%[1]s to run, retry, or play a job. Use %[1]sTab%[1]s, arrow keys, or
		  %[1]sh%[1]s/%[1]sj%[1]s/%[1]sk%[1]s/%[1]sl%[1]s to navigate the modal, and %[1]sEnter%[1]s to confirm.
		- %[1]sCtrl+D%[1]s to cancel a job. If the selected job isn't running or pending,
		  quits the CI/CD view.
		- %[1]sCtrl+S%[1]s to show the full name of the selected job.
		- %[1]sCtrl+Q%[1]s to quit the CI/CD view.
		- %[1]sCtrl+Space%[1]s to suspend application and view the logs. Similar to %[1]sglab ci trace%[1]s.
		- Supports %[1]svi%[1]s style bindings and arrow keys for navigating jobs and logs.

		Job names too long for their box scroll while the job is selected.
	`, "`"),
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
			mcpannotations.Interactive: "true",
		},
		Example: heredoc.Doc(`
			# Use the current branch
			glab ci view

			# View the latest pipeline on main
			glab ci view main

			# View the latest pipeline on main using a flag
			glab ci view -b main

			# View the latest pipeline on main for another project
			glab ci view -b main -R myusername/myproject`),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.complete(args); err != nil {
				return err
			}

			return opts.run(cmd.Context())
		},
	}

	pipelineCIView.Flags().
		StringVarP(&opts.refName, "branch", "b", "", "Check pipeline status for a branch or tag. Defaults to the current branch.")
	pipelineCIView.Flags().BoolVarP(&opts.openInBrowser, "web", "w", false, "Open pipeline in a browser. Uses the default browser, or the browser specified in the BROWSER environment variable.")
	pipelineCIView.Flags().Int64VarP(&opts.pipelineID, "pipelineid", "p", 0, "Check pipeline status for a specific pipeline ID.")
	pipelineCIView.MarkFlagsMutuallyExclusive("branch", "pipelineid")

	return pipelineCIView
}

func (o *options) complete(args []string) error {
	if o.refName == "" {
		if len(args) == 1 {
			o.refName = args[0]
		} else {
			refName, err := git.CurrentBranch()
			if err != nil {
				return err
			}
			o.refName = refName
		}
	}

	return nil
}

func (o *options) run(ctx context.Context) error {
	// Check if we're in an interactive terminal (TTY required for TUI)
	if !o.io.IsOutputTTY() {
		return fmt.Errorf("ci view requires an interactive terminal (TTY).\nFor non-interactive use, try:\n  - 'glab ci status' to check pipeline status\n  - 'glab ci get' to view pipeline details\n  - 'glab ci trace' to view job logs")
	}

	client, err := o.gitlabClient()
	if err != nil {
		return err
	}

	repo, err := o.baseRepo()
	if err != nil {
		return err
	}

	projectID := repo.FullName()

	var pipeline *gitlab.Pipeline
	if o.pipelineID != 0 {
		pipeline, _, err = client.Pipelines.GetPipeline(projectID, o.pipelineID)
		if err != nil {
			return fmt.Errorf("can't get pipeline #%d info: %w", o.pipelineID, err)
		}
	} else {
		// The commit's newest pipeline may belong to another branch.
		pipeline, err = ciutils.GetPipelineWithFallback(ctx, client, projectID, o.refName, o.io)
		if err != nil {
			return err
		}
	}

	if o.openInBrowser { // open in browser if --web flag is specified
		if o.io.IsOutputTTY() {
			o.io.LogErrorf("Opening %s in your browser.\n", utils.DisplayURL(pipeline.WebURL))
		}

		cfg := o.config()
		browser, _ := cfg.Get(repo.RepoHost(), "browser")
		return utils.OpenInBrowser(pipeline.WebURL, browser)
	}

	// The job grid, logs, cancel, and retry all read the top of this stack to
	// decide which pipeline they are acting on.
	pipelines = append(make([]gitlab.PipelineInfo, 0, 10), pipelineInfo(pipeline))

	// Use terminal default colors instead of tview's hardcoded white-on-black theme.
	tview.Styles = tview.Theme{}

	root := newPipelineViewRoot(pipeline)

	boxes = make(map[string]*tview.TextView)
	jobsCh := make(chan []*ViewJob)
	forceUpdateCh := make(chan bool)
	inputCh := make(chan struct{})

	screen, err := tcell.NewScreen()
	if err != nil {
		return err
	}
	defer func() {
		if screen != nil {
			screen.Fini()
		}
	}()
	app := tview.NewApplication()
	defer recoverPanic(app)

	var navi navigator
	app.SetInputCapture(inputCapture(ctx, app, root, &navi, inputCh, forceUpdateCh, o, client))
	go updateJobs(ctx, app, jobsCh, forceUpdateCh, client)
	go func() {
		defer recoverPanic(app)
		var topRow int
		for {
			app.SetFocus(root)
			jobsView(ctx, app, jobsCh, inputCh, root, client, &topRow)
			app.Draw()
		}
	}()
	if err := app.SetScreen(screen).SetRoot(root, true).SetAfterDrawFunc(linkJobsView(app)).Run(); err != nil {
		return err
	}
	return nil
}

func newPipelineViewRoot(pipeline *gitlab.Pipeline) *tview.Pages {
	root := tview.NewPages()
	root.
		SetBackgroundColor(tcell.ColorDefault).
		SetBorderPadding(1, 1, 2, 2).
		SetBorder(true).
		SetTitle(fmt.Sprintf(" Pipeline #%d triggered %s by %s ", pipeline.ID, utils.TimeToPrettyTimeAgo(*pipeline.CreatedAt), pipeline.User.Name))
	return root
}

// Styles for making the focused button visible
var buttonActivatedStyle = tcell.StyleDefault.Underline(true).Bold(true).Reverse(true)

// handleBridgeJobSelection handles the user pressing Enter on a bridge job (downstream pipeline trigger).
// It navigates to the downstream pipeline if it exists, or shows an informational modal if it doesn't.
func handleBridgeJobSelection(app *tview.Application, root *tview.Pages, forceUpdateCh chan<- bool, navi *navigator) {
	// If downstream pipeline exists, navigate to it
	if curJob.OriginalBridge.DownstreamPipeline != nil {
		pipelines = append(pipelines, *curJob.OriginalBridge.DownstreamPipeline)
		curJob = nil
		// Reset cursor: the child pipeline has a different jobs slice, so a stale
		// idx/depth from the parent can index past the end and crash Navigate (#8313).
		*navi = navigator{}
		forceUpdateCh <- true
		app.ForceDraw()
		return
	}

	// No downstream pipeline exists yet - show informational modal
	modalVisible = true

	// Determine appropriate message based on job status
	// Note: We suggest GitLab UI instead of Ctrl+R/P because bridge jobs cannot be
	// manually triggered via the CLI - they are excluded from the run/retry commands
	// (see line 377: if curJob.Kind != Job { break })
	var message string
	switch curJob.Status {
	case string(gitlab.Manual):
		message = fmt.Sprintf("Downstream pipeline '%s' is waiting to be triggered.\n\nStatus: %s\n\nThis trigger will create a child pipeline when it runs.\nTrigger it via the GitLab UI or wait for the pipeline to run it.", curJob.Name, curJob.Status)
	case string(gitlab.Pending), string(gitlab.Created):
		message = fmt.Sprintf("Downstream pipeline '%s' has not started yet.\n\nStatus: %s\n\nThis trigger will create a child pipeline when it runs.", curJob.Name, curJob.Status)
	case string(gitlab.Skipped):
		message = fmt.Sprintf("Downstream pipeline '%s' was skipped and won't create a child pipeline.\n\nStatus: %s", curJob.Name, curJob.Status)
	default:
		message = fmt.Sprintf("Downstream pipeline '%s' has not triggered a child pipeline yet.\n\nStatus: %s\n\nThe child pipeline will appear here once the trigger completes.", curJob.Name, curJob.Status)
	}

	modal := tview.NewModal().
		SetBackgroundColor(tcell.ColorDefault).
		SetText(tview.Escape(message)).
		AddButtons([]string{"OK"}).
		SetButtonActivatedStyle(buttonActivatedStyle).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			modalVisible = false
			root.RemovePage("downstream-info")
			app.ForceDraw()
		})
	root.AddAndSwitchToPage("downstream-info", modal, false)
	app.ForceDraw()
}

// jobNamePage is the page name of the modal opened by showJobName.
const jobNamePage = "job-name"

// showJobName opens a modal with the full name of the selected job
func showJobName(app *tview.Application, root *tview.Pages) {
	modalVisible = true
	modal := tview.NewModal().
		SetBackgroundColor(tcell.ColorDefault).
		SetText(tview.Escape(fmt.Sprintf("Full job name:\n%s", curJob.Name))).
		AddButtons([]string{"OK"}).
		SetButtonActivatedStyle(buttonActivatedStyle).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			modalVisible = false
			root.RemovePage(jobNamePage)
			app.ForceDraw()
		})
	root.AddAndSwitchToPage(jobNamePage, modal, false)
	app.ForceDraw()
}

func inputCapture(
	ctx context.Context,
	app *tview.Application,
	root *tview.Pages,
	navi *navigator,
	inputCh chan<- struct{},
	forceUpdateCh chan<- bool,
	opts *options,
	apiClient *gitlab.Client,
) func(event *tcell.EventKey) *tcell.EventKey {
	return func(event *tcell.EventKey) *tcell.EventKey {
		if event.Rune() == 'q' || event.Key() == tcell.KeyEscape {
			switch {
			case modalVisible:
				modalVisible = !modalVisible
				root.HidePage("yesno")
				root.RemovePage(jobNamePage)
				if inputCh == nil {
					inputCh <- struct{}{}
				}
			case logsVisible:
				logsVisible = !logsVisible
				root.HidePage(logsPageKey(curJob))
				if inputCh == nil {
					inputCh <- struct{}{}
				}
				app.ForceDraw()
			// Only a descent stacks a second pipeline; at the bottom, quit.
			case len(pipelines) > 1:
				pipelines = pipelines[:len(pipelines)-1]
				curJob = nil
				// Reset cursor: see comment in handleBridgeJobSelection (#8313).
				*navi = navigator{}
				forceUpdateCh <- true
				app.ForceDraw()
			default:
				app.Stop()
				return nil
			}
		}
		event = normalizeViKeys(event)
		if !modalVisible && !logsVisible && len(jobs) > 0 {
			if next := navi.Navigate(jobs, event); next != curJob {
				curJob = next
				select {
				case inputCh <- struct{}{}:
				default:
				}
			}
		}
		event = normalizeCtrlM(event)
		switch event.Key() {
		case tcell.KeyCtrlQ:
			app.Stop()
			return nil
		case tcell.KeyCtrlD:
			if curJob.Kind == Job && (curJob.Status == string(gitlab.Pending) || curJob.Status == string(gitlab.Running)) {
				modalVisible = true
				modal := tview.NewModal().
					SetBackgroundColor(tcell.ColorDefault).
					SetText(tview.Escape(fmt.Sprintf("Are you sure you want to cancel %s?", curJob.Name))).
					AddButtons([]string{"✘ No", "✔ Yes"}).
					SetButtonActivatedStyle(buttonActivatedStyle).
					SetDoneFunc(func(buttonIndex int, buttonLabel string) {
						modalVisible = false
						root.RemovePage("yesno")
						if buttonLabel == "✘ No" {
							app.ForceDraw()
							return
						}
						root.RemovePage(logsPageKey(curJob))
						app.ForceDraw()
						job, _, err := apiClient.Jobs.CancelJob(curProjectID(app), curJob.ID)
						if err != nil {
							app.Stop()
							log.Fatal(err)
						}
						if job != nil {
							curJob = ViewJobFromJob(job)
							app.ForceDraw()
						}
					})
				root.AddAndSwitchToPage("yesno", modal, false)
				inputCh <- struct{}{}
				app.ForceDraw()
				return nil
			}
		case tcell.KeyCtrlP, tcell.KeyCtrlR:
			if modalVisible || curJob.Kind != Job {
				break
			}
			modalVisible = true
			modal := tview.NewModal().
				SetBackgroundColor(tcell.ColorDefault).
				SetText(tview.Escape(fmt.Sprintf("Are you sure you want to run %s?", curJob.Name))).
				AddButtons([]string{"✘ No", "✔ Yes"}).
				SetButtonActivatedStyle(buttonActivatedStyle).
				SetDoneFunc(func(buttonIndex int, buttonLabel string) {
					modalVisible = false
					root.RemovePage("yesno")
					if buttonLabel != "✔ Yes" {
						app.ForceDraw()
						return
					}
					root.RemovePage(logsPageKey(curJob))
					app.ForceDraw()

					job, err := api.PlayOrRetryJobs(
						apiClient,
						curProjectID(app),
						curJob.ID,
						curJob.Status,
					)
					if err != nil {
						app.Stop()
						log.Fatal(err)
					}
					if job != nil {
						curJob = ViewJobFromJob(job)
						app.ForceDraw()
					}
				})
			root.AddAndSwitchToPage("yesno", modal, false)
			inputCh <- struct{}{}
			app.ForceDraw()
			return nil
		case tcell.KeyCtrlS:
			if modalVisible || curJob == nil {
				break
			}
			showJobName(app, root)
			inputCh <- struct{}{}
			return nil
		case tcell.KeyEnter:
			if !modalVisible {
				if curJob.Kind == Job {
					logsVisible = !logsVisible
					if !logsVisible {
						root.HidePage(logsPageKey(curJob))
					}
					inputCh <- struct{}{}
					app.ForceDraw()
				} else {
					// Downstream pipeline trigger selected
					handleBridgeJobSelection(app, root, forceUpdateCh, navi)
				}
				return nil
			}
		case tcell.KeyCtrlSpace:
			// A bridge ID is not a job ID. Enter descends into it instead.
			if curJob.Kind != Job {
				break
			}
			// curJob moves as the user navigates, so snapshot before suspending.
			traceJob := curJob
			traceProjectID := curProjectID(app)
			app.Suspend(func() {
				ctx, cancel := context.WithCancel(ctx)
				go func() {
					err := ciutils.RunTraceJob(
						ctx,
						apiClient,
						opts.io.StdOut,
						traceProjectID,
						traceJob.ID,
						ciutils.DefaultTracePollInterval,
					)
					if err != nil {
						app.Stop()
						log.Fatal(err)
					}
					if ctx.Err() == nil {
						fmt.Println("\nPress <Enter> to resume the ci GUI view.")
					}
				}()
				reader := bufio.NewReader(os.Stdin)
				for {
					r, _, err := reader.ReadRune()
					if !errors.Is(err, io.EOF) && err != nil {
						app.Stop()
						log.Fatal(err)
					}
					if r == '\n' {
						cancel()
						break
					}
				}
			})
			if inputCh == nil {
				inputCh <- struct{}{}
			}
			return nil
		}
		if inputCh == nil {
			inputCh <- struct{}{}
		}
		return event
	}
}

// pipelineInfo narrows a pipeline to the shape the stack holds, matching the
// downstream pipelines that arrive from bridges.
func pipelineInfo(p *gitlab.Pipeline) gitlab.PipelineInfo {
	return gitlab.PipelineInfo{
		ID:        p.ID,
		IID:       p.IID,
		ProjectID: p.ProjectID,
		Status:    p.Status,
		Source:    string(p.Source),
		Ref:       p.Ref,
		SHA:       p.SHA,
		Name:      p.Name,
		WebURL:    p.WebURL,
		UpdatedAt: p.UpdatedAt,
		CreatedAt: p.CreatedAt,
	}
}

// curProjectID returns the project owning the pipeline being viewed. Resolve it
// per action: descending into a child pipeline changes it.
func curProjectID(app *tview.Application) int64 {
	pipeline, err := curPipeline()
	if err != nil {
		app.Stop()
		log.Fatalf("%v", err)
	}
	return pipeline.ProjectID
}

// logsPageKey names a job's cached trace page. Parent and child pipelines
// reuse job names, so only the ID is unique.
func logsPageKey(job *ViewJob) string {
	return fmt.Sprintf("logs-%d", job.ID)
}

func normalizeCtrlM(event *tcell.EventKey) *tcell.EventKey {
	if event.Key() == tcell.KeyCtrlM {
		return tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone)
	}
	return event
}

var viKeys = map[rune]tcell.Key{
	'h': tcell.KeyLeft,
	'j': tcell.KeyDown,
	'k': tcell.KeyUp,
	'l': tcell.KeyRight,
}

func normalizeViKeys(event *tcell.EventKey) *tcell.EventKey {
	if event.Key() != tcell.KeyRune {
		return event
	}
	if key, ok := viKeys[event.Rune()]; ok {
		return tcell.NewEventKey(key, 0, event.Modifiers())
	}
	return event
}

var (
	logsVisible, modalVisible bool
	curJob                    *ViewJob
	jobs                      []*ViewJob
	pipelines                 []gitlab.PipelineInfo
	boxes                     map[string]*tview.TextView

	// titleScroll marquees the name of the selected job, see titleScroller.
	titleScroll titleScroller
)

const (
	// maxTitle is the number of columns a job box gives its title. The box is
	// drawn maxTitle+2 wide and tview draws the title between the borders.
	maxTitle = 20
	// statusWidth is the width of the status glyph and the space that precedes
	// every job title, for example "✔ ".
	statusWidth = 2
	// scrollPause is how many redraws the marquee rests at each end of a job
	// name before moving on, so that both ends stay readable.
	scrollPause = 7
)

// titleScroller marquees the title of the selected job, so a name too long for
// its box can still be read in full. It advances one column per redraw of the
// jobs view.
type titleScroller struct {
	jobName string // name of the job being scrolled
	offset  int    // leading runes of the name already scrolled past
	pause   int    // redraws spent resting at the current offset
}

// follow points the scroller at job, restarting from the first character
// whenever the selection moves.
func (s *titleScroller) follow(jobName string) {
	if s.jobName != jobName {
		*s = titleScroller{jobName: jobName}
	}
}

// scroll returns the leading part of name that fits in width display columns
// at the current marquee offset, and advances the marquee. Names that already
// fit are returned untouched. The offset counts runes but the window is
// measured in columns, so a double-width rune (CJK, emoji) is never split and
// the result never exceeds width columns.
func (s *titleScroller) scroll(name string, width int) string {
	runes := []rune(name)
	if width < 1 || runewidth.StringWidth(name) <= width {
		s.offset, s.pause = 0, 0
		return name
	}
	// tailStart is the smallest offset whose remaining runes still fit in
	// width columns: the marquee's resting place at the end of the name.
	w, tailStart := 0, len(runes)
	for tailStart > 0 {
		rw := runewidth.RuneWidth(runes[tailStart-1])
		if w+rw > width {
			break
		}
		w += rw
		tailStart--
	}
	if s.offset > tailStart {
		s.offset = tailStart
	}

	w, end := 0, s.offset
	for end < len(runes) {
		rw := runewidth.RuneWidth(runes[end])
		if w+rw > width {
			break
		}
		w += rw
		end++
	}
	visible := string(runes[s.offset:end])

	atEnd := s.offset >= tailStart
	switch {
	case (s.offset == 0 || atEnd) && s.pause < scrollPause:
		s.pause++
	case atEnd:
		s.offset, s.pause = 0, 0
	default:
		s.offset++
		s.pause = 0
	}
	return visible
}

// bracketEscaper wraps a writer and escapes square brackets for tview, but preserves ANSI escape sequences.
// This is necessary because tview interprets square brackets as color tag markers.
// For example, [MASKED] would be treated as a color tag and stripped from display.
// By escaping closing brackets to [], we prevent tview from parsing literal brackets as tags.
type bracketEscaper struct {
	io.Writer
}

func (b *bracketEscaper) Write(p []byte) (int, error) {
	// Build escaped output, preserving ANSI escape sequences
	// In tview's escaping convention, only closing ] needs to be escaped to []
	var result strings.Builder
	i := 0
	for i < len(p) {
		// Check if this is the start of an ANSI escape sequence: ESC [
		switch {
		case i < len(p)-1 && p[i] == '\x1b' && p[i+1] == '[':
			// Find the end of the ANSI sequence (ends with a letter)
			result.WriteByte(p[i])   // ESC
			result.WriteByte(p[i+1]) // [
			i += 2
			// Copy the rest of the ANSI sequence
			for i < len(p) && !((p[i] >= 'A' && p[i] <= 'Z') || (p[i] >= 'a' && p[i] <= 'z')) {
				result.WriteByte(p[i])
				i++
			}
			if i < len(p) {
				result.WriteByte(p[i]) // Final letter
				i++
			}
		case p[i] == ']':
			// Literal closing bracket - escape it for tview by replacing with []
			result.WriteString("[]")
			i++
		default:
			result.WriteByte(p[i])
			i++
		}
	}

	// Write the escaped data to the underlying writer
	_, err := b.Writer.Write([]byte(result.String()))
	if err != nil {
		return 0, err
	}
	// Return the number of bytes consumed from input (per io.Writer contract)
	// We successfully processed all input bytes even though output may be longer
	return len(p), nil
}

// curPipeline returns the pipeline being viewed: the top of the stack run()
// seeds and descending into a child pipeline pushes onto.
func curPipeline() (gitlab.PipelineInfo, error) {
	if len(pipelines) == 0 {
		return gitlab.PipelineInfo{}, errors.New("no pipeline is being viewed")
	}
	return pipelines[len(pipelines)-1], nil
}

// navigator manages the internal state for processing tcell.EventKeys
type navigator struct {
	depth, idx int
}

// Navigate uses the ci stages as boundaries and returns the currently focused
// job index after processing a *tcell.EventKey
func (n *navigator) Navigate(jobs []*ViewJob, event *tcell.EventKey) *ViewJob {
	// Defensive clamp: callers reset navi when switching pipelines, but a stale
	// idx left over from a larger jobs slice would otherwise panic here (#8313).
	if n.idx >= len(jobs) {
		n.idx = 0
		n.depth = 0
	}
	stage := jobs[n.idx].Stage
	prev, next := adjacentStages(jobs, stage)
	switch event.Key() {
	case tcell.KeyLeft:
		stage = prev
	case tcell.KeyRight:
		stage = next
	}
	l, u := stageBounds(jobs, stage)

	switch event.Key() {
	case tcell.KeyDown:
		n.depth++
		if n.depth > u-l {
			n.depth = u - l
		}
	case tcell.KeyUp:
		n.depth--
	}
	switch event.Rune() {
	case 'g':
		n.depth = 0
	case 'G':
		n.depth = u - l
	}

	if n.depth < 0 {
		n.depth = 0
	}
	n.idx = min(l+n.depth, u)
	return jobs[n.idx]
}

func stageBounds(jobs []*ViewJob, s string) (int, int) {
	if len(jobs) <= 1 {
		return 0, 0
	}
	var l, u int
	p := jobs[0].Stage
	for i, v := range jobs {
		if v.Stage != s && u != 0 {
			return l, u
		}
		if v.Stage != p {
			l = i
			p = v.Stage
		}
		if v.Stage == s {
			u = i
		}
	}
	return l, u
}

func adjacentStages(jobs []*ViewJob, s string) (string, string) {
	if len(jobs) == 0 {
		return "", ""
	}
	p := jobs[0].Stage

	var n string
	for _, v := range jobs {
		if v.Stage != s && n != "" {
			n = v.Stage
			return p, n
		}
		if v.Stage == s {
			n = "cur"
		}
		if n == "" {
			p = v.Stage
		}
	}
	n = jobs[len(jobs)-1].Stage
	return p, n
}

// jobStatus maps a job's status to the glyph shown in its box title and the
// colour of the box border. Statuses with no colour of their own return
// tcell.ColorDefault, which leaves the border as it is.
func jobStatus(job *ViewJob) (rune, tcell.Color) {
	switch job.Status {
	case string(gitlab.Success):
		return '✔', tcell.ColorGreen
	case string(gitlab.Failed):
		if job.AllowFailure {
			return '!', tcell.ColorOrange
		}
		return '✘', tcell.ColorRed
	case string(gitlab.Running):
		return '●', tcell.ColorBlue
	case string(gitlab.Pending):
		return '●', tcell.ColorYellow
	case string(gitlab.Manual):
		return '■', tcell.ColorGrey
	case string(gitlab.Canceled):
		return 'Ø', tcell.ColorDefault
	case string(gitlab.Skipped):
		return '»', tcell.ColorDefault
	}
	return 0, tcell.ColorDefault
}

// jobName returns the job name as shown in its box title. Pipelines are often
// written with a "<job>:<stage>" naming pattern to tell apart the same service
// built in different stages, and the stage suffix tends to make the title
// spill over the width of the box, so it is trimmed.
func jobName(job *ViewJob) string {
	return strings.TrimSuffix(job.Name, ":"+job.Stage)
}

func jobsView(
	ctx context.Context,
	app *tview.Application,
	jobsCh <-chan []*ViewJob,
	inputCh <-chan struct{},
	root *tview.Pages,
	apiClient *gitlab.Client,
	topRow *int,
) {
	select {
	case jobs = <-jobsCh:
	case <-inputCh:
	case <-time.After(time.Millisecond * 250):
	}
	if jobs == nil {
		jobs = <-jobsCh
	}
	if curJob == nil && len(jobs) > 0 {
		curJob = jobs[0]
		*topRow = 0
	}
	if modalVisible {
		return
	}
	if logsVisible {
		logsKey := logsPageKey(curJob)
		if !root.SwitchToPage(logsKey).HasPage(logsKey) {
			tv := tview.NewTextView()
			tv.
				SetDynamicColors(true).
				SetBackgroundColor(tcell.ColorDefault).
				SetBorderPadding(0, 0, 1, 1).
				SetBorder(true)

			// curJob moves as the user navigates, so snapshot it before the
			// goroutine reads it.
			traceJob := curJob
			traceProjectID := curProjectID(app)

			go func() {
				// Chain: bracketEscaper -> vtclean -> ANSIWriter -> TextView
				//
				// The bracketEscaper must come FIRST in the chain to escape literal square
				// brackets (like [MASKED]) before they reach tview. This prevents tview from
				// interpreting them as color tags and removing them.
				//
				// Flow:
				// 1. Raw trace with ANSI codes and [MASKED] text
				// 2. bracketEscaper: Escapes ] to [] while preserving ANSI codes
				// 3. vtclean: Cleans terminal control sequences, preserves ANSI colors
				// 4. ANSIWriter: Converts ANSI codes to tview color tags
				// 5. TextView: Displays with colors and escaped brackets
				ansiWriter := tview.ANSIWriter(tv)
				vtcleanWriter := vtclean.NewWriter(ansiWriter, true)
				bracketWriter := &bracketEscaper{Writer: vtcleanWriter}

				err := ciutils.RunTraceJob(
					ctx,
					apiClient,
					bracketWriter,
					traceProjectID,
					traceJob.ID,
					ciutils.DefaultTracePollInterval,
				)
				if err != nil {
					app.Stop()
					log.Fatal(err)
				}
			}()
			root.AddAndSwitchToPage(logsKey, tv, true)
		}
		return
	}
	px, py, maxX, maxY := root.GetInnerRect()
	const jobHeight, rowStride = 4, 5
	firstJobY := max(maxY/6, py+3)
	visibleRows := max(0, (py+maxY-firstJobY+rowStride-jobHeight)/rowStride)
	selected := curJob
	var stageRows []int
	longest, selectedRow := 0, -1
	for i, j := range jobs {
		if i == 0 || j.Stage != jobs[i-1].Stage {
			stageRows = append(stageRows, 0)
		}
		stage := len(stageRows) - 1
		if j.Stage == selected.Stage && j.Name == selected.Name {
			selectedRow = stageRows[stage]
		}
		stageRows[stage]++
		longest = max(longest, stageRows[stage])
	}
	if selectedRow < 0 {
		selected, selectedRow = jobs[0], 0
		curJob = selected
	}
	*topRow = min(*topRow, max(0, longest-visibleRows))
	*topRow = min(selectedRow, max(*topRow, selectedRow-visibleRows+1))

	stageIdx, rowIdx := -1, 0
	boxKeys := make(map[string]bool)
	titleScroll.follow(selected.Name)
	for i, j := range jobs {
		newStage := i == 0 || j.Stage != jobs[i-1].Stage
		if newStage {
			stageIdx++
			rowIdx = 0
		}
		boxX := px + maxX/len(stageRows)*stageIdx
		if newStage {
			key := "stage-" + j.Stage
			boxKeys[key] = true
			b := box(root, key, boxX, firstJobY-4, maxTitle+2, 3)
			b.SetText(cases.Title(language.English).String(j.Stage)).SetTextAlign(tview.AlignCenter)

			showMore := func(arrow string, y, count int) {
				if count > 0 {
					key := arrow + "-stage-" + j.Stage
					boxKeys[key] = true
					notice := box(root, key, boxX, y, maxTitle+2, 1)
					notice.SetBorder(false)
					notice.SetTextAlign(tview.AlignCenter).SetText(fmt.Sprintf("%s %d more", arrow, count))
				}
			}
			showMore("↑", firstJobY-1, min(*topRow, stageRows[stageIdx]))
			showMore("↓", py+maxY, stageRows[stageIdx]-*topRow-visibleRows)
		}

		key := "jobs-" + j.Name
		boxKeys[key] = true
		row := rowIdx - *topRow
		rowIdx++
		x, y, w, h := boxX, firstJobY+row*rowStride, maxTitle+2, jobHeight
		if row < 0 || row >= visibleRows {
			box(root, key, x, y, w, 0)
			continue
		}
		b := box(root, key, x, y, w, h)
		// The scope of jobs to show, one or array of: created, pending, running,
		// failed, success, canceled, skipped; showing all jobs if none provided
		statChar, borderColor := jobStatus(j)
		if borderColor != tcell.ColorDefault {
			b.SetBorderColor(borderColor)
		}
		name := jobName(j)
		// Measure the escaped title, which is what tview draws: it reads an
		// unescaped "[step]" in a name as a colour tag and counts it as no
		// columns at all, so a name that overflows can pass for one that fits.
		title := tview.Escape(fmt.Sprintf("%c %s", statChar, name))
		if tview.TaggedStringWidth(title) > maxTitle {
			// tview default aligns center, which is nice, but if
			// the title is too long we want to bias towards seeing
			// the beginning of it
			b.SetTitleAlign(tview.AlignLeft)
			// The selected job scrolls its name so the whole of it can be
			// read. Every other box shows the name from the start again.
			if j.Name == selected.Name && j.Stage == selected.Stage {
				title = tview.Escape(fmt.Sprintf("%c %s", statChar, titleScroll.scroll(name, maxTitle-statusWidth)))
			}
		}
		b.SetTitle(title)

		triggerText := ""
		if j.Kind == Bridge {
			triggerText = "»"
		}
		if j.StartedAt != nil {
			end := time.Now()
			if j.FinishedAt != nil {
				end = *j.FinishedAt
			}
			b.SetText(triggerText + "\n" + utils.FmtDuration(end.Sub(*j.StartedAt)))
		} else {
			b.SetText(triggerText)
		}
		b.SetTextAlign(tview.AlignRight)
	}
	for k := range boxes {
		if !boxKeys[k] {
			root.RemovePage(k)
		}
	}
	root.SendToFront("jobs-" + selected.Name)
}

func box(root *tview.Pages, key string, x, y, w, h int) *tview.TextView {
	b, ok := boxes[key]
	if !ok {
		b = tview.NewTextView()
		b.
			SetBackgroundColor(tcell.ColorDefault).
			SetBorder(true)
		boxes[key] = b
	}
	b.SetRect(x, y, w, h)

	if h == 0 {
		root.HidePage(key)
	} else {
		root.AddPage(key, b, false, true)
	}
	return b
}

func recoverPanic(app *tview.Application) {
	if r := recover(); r != nil {
		app.Stop()
		log.Fatalf("%s\n%s\n", r, string(debug.Stack()))
	}
}

const maxStageLookupAttempts = 3

func updateJobs(
	ctx context.Context,
	app *tview.Application,
	jobsCh chan<- []*ViewJob,
	forceUpdateCh <-chan bool,
	apiClient *gitlab.Client,
) {
	defer recoverPanic(app)
	var previousPipelineID int64
	var stageNames []string
	var retryStagesAt time.Time
	var stageAttempts int
	for ctx.Err() == nil {
		if modalVisible {
			time.Sleep(time.Second * 1)
			continue
		}
		var jobs []*gitlab.Job
		var bridges []*gitlab.Bridge
		pipeline, err := curPipeline()
		if err != nil {
			app.Stop()
			//nolint:gocritic // app.Stop() restores the terminal; the deferred recover only handles panics
			log.Fatalf("%v", err)
		}
		jobs, bridges, err = api.PipelineJobsWithID(
			apiClient,
			pipeline.ProjectID,
			pipeline.ID,
		)
		if err != nil {
			app.Stop()
			log.Fatalf("failed to find CI jobs: %v", err)
		}
		if len(jobs) == 0 && len(bridges) == 0 {
			app.Stop()
			log.Fatal("No jobs found in the pipeline. Your '.gitlab-ci.yml' file might be invalid, or the pipeline triggered no jobs.")
		}
		viewJobs := make([]*ViewJob, 0, len(jobs)+len(bridges))
		for _, j := range jobs {
			viewJobs = append(viewJobs, ViewJobFromJob(j))
		}
		for _, b := range bridges {
			viewJobs = append(viewJobs, ViewJobFromBridge(b))
		}
		if pipeline.ID != previousPipelineID {
			stageAttempts = 0
			retryStagesAt = time.Time{}
		}
		if pipeline.ID != previousPipelineID || (!retryStagesAt.IsZero() && !time.Now().Before(retryStagesAt)) {
			stageCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			names, stageErr := api.PipelineStageNames(stageCtx, apiClient, pipeline.ProjectID, pipeline.IID)
			cancel()
			stageNames = names
			retryStagesAt = time.Time{}
			if stageErr != nil {
				dbg.Debugf("failed to fetch pipeline stages, using first-seen stage order: %v", stageErr)
				stageAttempts++
				if stageAttempts < maxStageLookupAttempts {
					retryStagesAt = time.Now().Add(30 * time.Second)
				}
			} else {
				stageAttempts = 0
			}
			previousPipelineID = pipeline.ID
		}
		displayJobs := latestJobs(viewJobs)
		orderJobsByStage(displayJobs, stageNames)
		select {
		case jobsCh <- displayJobs:
		case <-ctx.Done():
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-forceUpdateCh:
		case <-time.After(time.Second * 5):
		}

	}
}

func orderJobsByStage(jobs []*ViewJob, stageNames []string) {
	rank := make(map[string]int, len(stageNames))
	for i, name := range stageNames {
		rank[name] = i
	}
	next := len(stageNames)
	for _, job := range jobs {
		if _, exists := rank[job.Stage]; !exists {
			rank[job.Stage] = next
			next++
		}
	}
	slices.SortStableFunc(jobs, func(a, b *ViewJob) int {
		return cmp.Compare(rank[a.Stage], rank[b.Stage])
	})
}

func linkJobsView(app *tview.Application) func(screen tcell.Screen) {
	return func(screen tcell.Screen) {
		defer recoverPanic(app)
		err := linkJobs(screen, jobs, boxes)
		if err != nil {
			app.Stop()
			log.Fatal(err)
		}
	}
}

func linkJobs(screen tcell.Screen, jobs []*ViewJob, boxes map[string]*tview.TextView) error {
	if logsVisible || modalVisible {
		return nil
	}
	for i, j := range jobs {
		if _, ok := boxes["jobs-"+j.Name]; !ok {
			return fmt.Errorf("jobs-%s not found at index: %d", jobs[i].Name, i)
		}
	}
	var padding int
	// find the amount of space between two jobs is adjacent stages
	for i, k := 0, 1; k < len(jobs); i, k = i+1, k+1 {
		if jobs[i].Stage == jobs[k].Stage {
			continue
		}
		x1, _, w, _ := boxes["jobs-"+jobs[i].Name].GetRect()
		x2, _, _, _ := boxes["jobs-"+jobs[k].Name].GetRect()
		stageWidth := x2 - x1 - w
		switch {
		case stageWidth <= 3:
			padding = 1
		case stageWidth <= 6:
			padding = 2
		case stageWidth > 6:
			padding = 3
		}
	}
	for i, k := 0, 1; k < len(jobs); i, k = i+1, k+1 {
		v1 := boxes["jobs-"+jobs[i].Name]
		v2 := boxes["jobs-"+jobs[k].Name]
		link(screen, v1.Box, v2.Box, padding,
			jobs[i].Stage == jobs[0].Stage,           // is first stage?
			jobs[i].Stage == jobs[len(jobs)-1].Stage) // is last stage?
	}
	return nil
}

func link(
	screen tcell.Screen,
	v1 *tview.Box,
	v2 *tview.Box,
	padding int,
	firstStage, lastStage bool,
) {
	x1, y1, w, h := v1.GetRect()
	x2, y2, _, h2 := v2.GetRect()
	if h2 == 0 || (x1 == x2 && h == 0) {
		return
	}

	dx, dy := x2-x1, y2-y1

	p := padding

	// drawing stages
	if dx != 0 {
		hline(screen, x1+w, y2+h2/2, dx-w)
		if dy != 0 {
			// dy != 0 means the last stage had multiple jobs
			screen.SetContent(x1+w+p-1, y2+h2/2, '╦', nil, tcell.StyleDefault)
		}
		return
	}

	// Drawing a job in the same stage
	// left of view
	if !firstStage {
		s, _, _ := screen.Get(x2-p, y1+h/2)
		if r, _ := utf8.DecodeRuneInString(s); r == '╚' {
			screen.SetContent(x2-p, y1+h/2, '╠', nil, tcell.StyleDefault)
		} else {
			screen.SetContent(x2-p, y1+h/2, '╦', nil, tcell.StyleDefault)
		}

		for i := 1; i < p; i++ {
			screen.SetContent(x2-i, y2+h/2, '═', nil, tcell.StyleDefault)
		}
		screen.SetContent(x2-p, y2+h/2, '╚', nil, tcell.StyleDefault)

		vline(screen, x2-p, y1+h-1, dy-1)
	}
	// right of view
	if !lastStage {
		s, _, _ := screen.Get(x2+w+p-1, y1+h/2)
		if r, _ := utf8.DecodeRuneInString(s); r == '┛' {
			screen.SetContent(x2+w+p-1, y1+h/2, '╣', nil, tcell.StyleDefault)
		}
		for i := range p - 1 {
			screen.SetContent(x2+w+i, y2+h/2, '═', nil, tcell.StyleDefault)
		}
		screen.SetContent(x2+w+p-1, y2+h/2, '╝', nil, tcell.StyleDefault)

		vline(screen, x2+w+p-1, y1+h-1, dy-1)
	}
}

func hline(screen tcell.Screen, x, y, l int) {
	for i := range l {
		screen.SetContent(x+i, y, '═', nil, tcell.StyleDefault)
	}
}

func vline(screen tcell.Screen, x, y, l int) {
	for i := range l {
		screen.SetContent(x, y+i, '║', nil, tcell.StyleDefault)
	}
}

// latestJobs keeps the first display position of each job and shows its latest attempt.
func latestJobs(jobs []*ViewJob) []*ViewJob {
	type jobKey struct {
		stage string
		name  string
	}
	positions := make(map[jobKey]int, len(jobs))
	out := make([]*ViewJob, 0, len(jobs))
	for _, job := range jobs {
		key := jobKey{stage: job.Stage, name: job.Name}
		if position, exists := positions[key]; exists {
			out[position] = job
			continue
		}
		positions[key] = len(out)
		out = append(out, job)
	}
	return out
}
