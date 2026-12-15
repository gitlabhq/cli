//go:build !integration

package view

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
	"github.com/mattn/go-runewidth"
	"github.com/rivo/tview"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/run"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/test"
)

// screenText returns everything rendered on screen, one row per line, for
// tests that assert on the text rather than on an exact layout.
func screenText(screen tcell.Screen) string {
	sx, sy := screen.Size()
	lines := make([]string, 0, sy)
	for y := range sy {
		runes := make([]rune, sx)
		for x := range sx {
			s, _, _ := screen.Get(x, y)
			runes[x], _ = utf8.DecodeRuneInString(s)
		}
		lines = append(lines, string(runes))
	}
	return strings.Join(lines, "\n")
}

func assertScreen(t *testing.T, screen tcell.Screen, expected []string) {
	t.Helper()

	sx, sy := screen.Size()
	assert.Equal(t, len(expected), sy)
	assert.Equal(t, len([]rune(expected[0])), sx)
	actual := make([]string, sy)
	for y, str := range expected {
		runes := make([]rune, len(str))
		row := []rune(str)
		for x := range row {
			s, _, _ := screen.Get(x, y)
			runes[x], _ = utf8.DecodeRuneInString(s)
		}

		actual[y] = strings.TrimRight(string(runes), string('\x00'))
		assert.Equal(t, str, actual[y])
	}
	t.Logf("Expected w: %d l: %d", len([]rune(expected[0])), len(expected))
	for _, str := range expected {
		t.Log(str)
	}
	t.Logf("Actual w: %d l: %d", sx, sy)
	for _, str := range actual {
		t.Log(str)
	}
}

func Test_line(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc     string
		lineF    func(screen tcell.Screen, x, y, l int)
		x, y, l  int
		expected []string
	}{
		{
			"hline",
			hline,
			2, 2, 5,
			[]string{
				"          ",
				"          ",
				"  ═════   ",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
			},
		},
		{
			"hline overflow",
			hline,
			2, 2, 10,
			[]string{
				"          ",
				"          ",
				"  ════════",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
			},
		},
		{
			"vline",
			vline,
			2, 2, 5,
			[]string{
				"          ",
				"          ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"          ",
				"          ",
				"          ",
			},
		},
		{
			"vline overflow",
			vline,
			2, 2, 10,
			[]string{
				"          ",
				"          ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
				"  ║       ",
			},
		},
	}

	for _, test := range tests {
		screen := tcell.NewSimulationScreen("UTF-8")
		err := screen.Init()
		if err != nil {
			t.Fatal(err)
		}
		// Set screen to matrix size
		screen.SetSize(len(test.expected), len(test.expected[0]))

		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			test.lineF(screen, test.x, test.y, test.l)
			screen.Show()
			assertScreen(t, screen, test.expected)
		})
	}
}

func testbox(x, y, w, h int) *tview.TextView { //nolint:unparam
	b := tview.NewTextView()
	b.
		SetBackgroundColor(tcell.ColorDefault).
		SetBorder(true).
		SetRect(x, y, w, h)
	return b
}

func Test_Link(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc        string
		b1, b2      *tview.Box
		first, last bool
		expected    []string
	}{
		{
			"first stage",
			testbox(2, 1, 3, 3).Box, testbox(2, 5, 3, 3).Box,
			true, false,
			[]string{
				"          ",
				"  ┌─┐     ",
				"  │ │     ",
				"  └─┘ ║   ",
				"      ║   ",
				"  ┌─┐ ║   ",
				"  │ │═╝   ",
				"  └─┘     ",
				"          ",
				"          ",
			},
		},
		{
			"last stage",
			testbox(5, 1, 3, 3).Box, testbox(5, 5, 3, 3).Box,
			false, true,
			[]string{
				"          ",
				"     ┌─┐  ",
				"   ╦ │ │  ",
				"   ║ └─┘  ",
				"   ║      ",
				"   ║ ┌─┐  ",
				"   ╚═│ │  ",
				"     └─┘  ",
				"          ",
				"          ",
			},
		},
		{
			"cross stage",
			testbox(1, 1, 3, 3).Box, testbox(7, 1, 3, 3).Box,
			false, false,
			[]string{
				"          ",
				" ┌─┐   ┌─┐",
				" │ │═══│ │",
				" └─┘   └─┘",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
				"          ",
			},
		},
	}

	for _, test := range tests {
		screen := tcell.NewSimulationScreen("UTF-8")
		err := screen.Init()
		if err != nil {
			t.Fatal(err)
		}
		// Set screen to matrix size
		screen.SetSize(len(test.expected), len(test.expected[0]))

		test.b1.Draw(screen)
		test.b2.Draw(screen)

		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			link(screen, test.b1, test.b2, 2, test.first, test.last)
			screen.Show()
			assertScreen(t, screen, test.expected)
		})
	}
}

func Test_LinkJobs(t *testing.T) {
	expected := []string{
		"                 ",
		" ┌─┐   ┌─┐   ┌─┐ ",
		" │ │╦═╦│ │╦═╦│ │ ",
		" └─┘║ ║└─┘║ ║└─┘ ",
		"    ║ ║   ║ ║    ",
		" ┌─┐║ ║┌─┐║ ║┌─┐ ",
		" │ │╝ ╠│ │╝ ╚│ │ ",
		" └─┘║ ║└─┘║  └─┘ ",
		"    ║ ║   ║      ",
		" ┌─┐║ ║┌─┐║      ",
		" │ │╝ ╚│ │╝      ",
		" └─┘║  └─┘       ",
		"    ║            ",
		" ┌─┐║            ",
		" │ │╝            ",
		" └─┘             ",
		"                 ",
	}
	jobs := []*ViewJob{
		{
			Name:  "stage1-job1",
			Stage: "stage1",
			Kind:  Job,
		},
		{
			Name:  "stage1-job2",
			Stage: "stage1",
			Kind:  Job,
		},
		{
			Name:  "stage1-job3",
			Stage: "stage1",
			Kind:  Job,
		},
		{
			Name:  "stage1-job4",
			Stage: "stage1",
			Kind:  Job,
		},
		{
			Name:  "stage2-job1",
			Stage: "stage2",
			Kind:  Bridge,
		},
		{
			Name:  "stage2-job2",
			Stage: "stage2",
			Kind:  Job,
		},
		{
			Name:  "stage2-job3",
			Stage: "stage2",
			Kind:  Job,
		},
		{
			Name:  "stage3-job1",
			Stage: "stage3",
			Kind:  Job,
		},
		{
			Name:  "stage3-job2",
			Stage: "stage3",
			Kind:  Job,
		},
	}
	boxes := map[string]*tview.TextView{
		"jobs-stage1-job1": testbox(1, 1, 3, 3),
		"jobs-stage1-job2": testbox(1, 5, 3, 3),
		"jobs-stage1-job3": testbox(1, 9, 3, 3),
		"jobs-stage1-job4": testbox(1, 13, 3, 3),

		"jobs-stage2-job1": testbox(7, 1, 3, 3),
		"jobs-stage2-job2": testbox(7, 5, 3, 3),
		"jobs-stage2-job3": testbox(7, 9, 3, 3),

		"jobs-stage3-job1": testbox(13, 1, 3, 3),
		"jobs-stage3-job2": testbox(13, 5, 3, 3),
	}

	screen := tcell.NewSimulationScreen("UTF-8")
	err := screen.Init()
	if err != nil {
		t.Fatal(err)
	}
	// Set screen to matrix size
	screen.SetSize(len(expected), len(expected[0]))

	for _, b := range boxes {
		b.Draw(screen)
	}

	err = linkJobs(screen, jobs, boxes)
	if err != nil {
		t.Fatal(err)
	}

	screen.Show()
	assertScreen(t, screen, expected)
}

func Test_LinkJobsNegative(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc  string
		jobs  []*ViewJob
		boxes map[string]*tview.TextView
	}{
		{
			"determinePadding -- first job missing",
			[]*ViewJob{
				{
					Name:  "stage1-job1",
					Stage: "stage1",
					Kind:  Job,
				},
			},
			map[string]*tview.TextView{
				"jobs-stage2-job1": testbox(1, 5, 3, 3),
				"jobs-stage2-job2": testbox(1, 9, 3, 3),
			},
		},
		{
			"determinePadding -- second job missing",
			[]*ViewJob{
				{
					Name:  "stage1-job1",
					Stage: "stage1",
					Kind:  Job,
				},
				{
					Name:  "stage2-job1",
					Stage: "stage2",
					Kind:  Job,
				},
				{
					Name:  "stage2-job2",
					Stage: "stage2",
					Kind:  Job,
				},
			},
			map[string]*tview.TextView{
				"jobs-stage1-job1": testbox(1, 1, 3, 3),
				"jobs-stage2-job2": testbox(1, 9, 3, 3),
			},
		},
		{
			"Link -- third job missing",
			[]*ViewJob{
				{
					Name:  "stage1-job1",
					Stage: "stage1",
					Kind:  Job,
				},
				{
					Name:  "stage2-job1",
					Stage: "stage2",
					Kind:  Job,
				},
				{
					Name:  "stage2-job2",
					Stage: "stage2",
					Kind:  Job,
				},
			},
			map[string]*tview.TextView{
				"jobs-stage1-job1": testbox(1, 1, 3, 3),
				"jobs-stage2-job1": testbox(1, 5, 3, 3),
			},
		},
	}
	for _, test := range tests {
		screen := tcell.NewSimulationScreen("UTF-8")
		err := screen.Init()
		if err != nil {
			t.Fatal(err)
		}
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			assert.Error(t, linkJobs(screen, test.jobs, test.boxes))
		})
	}
}

func Test_jobsView(t *testing.T) {
	expected := []string{
		"  ┌────────────────────┐      ┌────────────────────┐      ┌────────────────────┐        ",
		"  │       Stage1       │      │       Stage2       │      │       Stage3       │        ",
		"  └────────────────────┘      └────────────────────┘      └────────────────────┘        ",
		"                                                                                        ",
		// The selected job scrolls its name instead of being cut short with an ellipsis.
		"  ╔✔ stage1-job1-really╗      ┌● stage2-job1[step]─┐      ┌───■ stage3-job1────┐        ",
		"  ║                    ║      │                    │      │                    │        ",
		"  ║             01m 01s║═╦══╦═│                    │═╦══╦═│                    │        ",
		"  ╚════════════════════╝ ║  ║ └────────────────────┘ ║  ║ └────────────────────┘        ",
		"                         ║  ║                        ║  ║                               ",
		"  ┌───✔ stage1-job2────┐ ║  ║ ┌───● stage2-job2────┐ ║  ║ ┌───■ stage3-job2────┐        ",
		"  │                    │ ║  ║ │                    │ ║  ║ │                   »│        ",
		"  │                    │═╝  ╠═│                    │═╝  ╚═│                    │        ",
		"  └────────────────────┘ ║  ║ └────────────────────┘ ║    └────────────────────┘        ",
		"                         ║  ║                        ║                                  ",
		"  ┌───✔ stage1-job3────┐ ║  ║ ┌───● stage2-job3────┐ ║                                  ",
		"  │                    │ ║  ║ │                    │ ║                                  ",
		"  │                    │═╝  ╚═│                    │═╝                                  ",
		"  └────────────────────┘ ║    └────────────────────┘                                    ",
		"                         ║                                                              ",
		"  ┌───✘ stage1-job4────┐ ║                                                              ",
		"  │                    │ ║                                                              ",
		"  │                    │═╝                                                              ",
		"  └────────────────────┘                                                                ",
		"                                                                                        ",
		"                                                                                        ",
		"                                                                                        ",
	}
	now := time.Now()
	past := now.Add(time.Second * -61)
	fixture := []*ViewJob{
		{
			Name:       "stage1-job1-really-long",
			Stage:      "stage1",
			Status:     "success",
			StartedAt:  &past, // relies on test running in <1s we'll see how it goes
			FinishedAt: &now,
		},
		{
			Name:   "stage1-job2",
			Stage:  "stage1",
			Status: "success",
		},
		{
			Name:   "stage1-job3",
			Stage:  "stage1",
			Status: "success",
		},
		{
			Name:   "stage1-job4",
			Stage:  "stage1",
			Status: "failed",
		},
		{
			Name:   "stage2-job1[step]",
			Stage:  "stage2",
			Status: "running",
		},
		{
			Name:   "stage2-job2",
			Stage:  "stage2",
			Status: "running",
		},
		{
			Name:   "stage2-job3",
			Stage:  "stage2",
			Status: "pending",
		},
		{
			Name:   "stage3-job1",
			Stage:  "stage3",
			Status: "manual",
		},
		{
			Name:   "stage3-job2",
			Stage:  "stage3",
			Status: "manual",
			Kind:   Bridge,
		},
	}

	t.Cleanup(func() {
		boxes, jobs, curJob, titleScroll = nil, nil, nil, titleScroller{}
	})
	boxes = make(map[string]*tview.TextView)
	curJob = nil
	jobsCh := make(chan []*ViewJob, 1)
	root := tview.NewPages()
	root.SetBackgroundColor(tcell.ColorDefault).SetBorderPadding(1, 1, 2, 2)
	screen := tcell.NewSimulationScreen("UTF-8")
	require.NoError(t, screen.Init())
	t.Cleanup(screen.Fini)
	var topRow int
	render := func(height int) string {
		width := len([]rune(expected[0]))
		screen.SetSize(width, height)
		root.SetRect(0, 0, width, height)
		jobsCh <- fixture
		jobsView(t.Context(), nil, jobsCh, nil, root, nil, &topRow)
		root.Focus(func(p tview.Primitive) { p.Focus(nil) })
		screen.Clear()
		root.Draw(screen)
		require.NoError(t, linkJobs(screen, jobs, boxes))
		return screenText(screen)
	}

	render(len(expected))
	assertScreen(t, screen, expected)

	const shortHeight = 17
	render(shortHeight)
	connector, _, _ := screen.Get(26, 6)
	assert.Equal(t, "═", connector, "link into stage two from the clipped first stage")

	var navi navigator
	for _, step := range []struct {
		keys          string
		height        int
		shown, hidden []string
	}{
		{"", shortHeight, []string{"stage1-job1", "↓ 2 more"}, []string{"stage1-job4", "↑"}},
		{"jj", shortHeight, []string{"↑ 1 more", "↓ 1 more"}, nil},
		{"G", shortHeight, []string{"Stage1", "stage1-job4", "↑ 2 more"}, []string{"stage1-job1", "↓"}},
		{"", len(expected), []string{"stage1-job1", "stage1-job4"}, []string{"more"}},
		{"", shortHeight, []string{"stage1-job4"}, nil},
		{"g", shortHeight, []string{"stage1-job1", "↓ 2 more"}, []string{"stage1-job4"}},
	} {
		for _, key := range step.keys {
			event := tcell.NewEventKey(tcell.KeyRune, key, tcell.ModNone)
			curJob = navi.Navigate(jobs, normalizeViKeys(event))
		}
		grid := render(step.height)
		for _, label := range step.shown {
			assert.Contains(t, grid, label)
		}
		for _, label := range step.hidden {
			assert.NotContains(t, grid, label)
		}
	}
}

func Test_latestJobs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc     string
		jobs     []*ViewJob
		expected []*ViewJob
	}{
		{
			desc: "no newer jobs",
			jobs: []*ViewJob{
				{
					ID:    1,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
				{
					ID:    2,
					Name:  "stage1-job2",
					Stage: "stage1",
				},
				{
					ID:    3,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
			},
			expected: []*ViewJob{
				{
					ID:    1,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
				{
					ID:    2,
					Name:  "stage1-job2",
					Stage: "stage1",
				},
				{
					ID:    3,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
			},
		},
		{
			desc: "1 newer",
			jobs: []*ViewJob{
				{
					ID:    1,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
				{
					ID:    2,
					Name:  "stage1-job2",
					Stage: "stage1",
				},
				{
					ID:    3,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
				{
					ID:    4,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
			},
			expected: []*ViewJob{
				{
					ID:    4,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
				{
					ID:    2,
					Name:  "stage1-job2",
					Stage: "stage1",
				},
				{
					ID:    3,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
			},
		},
		{
			desc: "2 newer",
			jobs: []*ViewJob{
				{
					ID:    1,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
				{
					ID:    2,
					Name:  "stage1-job2",
					Stage: "stage1",
				},
				{
					ID:    3,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
				{
					ID:    4,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
				{
					ID:    5,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
			},
			expected: []*ViewJob{
				{
					ID:    5,
					Name:  "stage1-job1",
					Stage: "stage1",
				},
				{
					ID:    2,
					Name:  "stage1-job2",
					Stage: "stage1",
				},
				{
					ID:    4,
					Name:  "stage1-job3",
					Stage: "stage1",
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			jobs := latestJobs(test.jobs)
			assert.Equal(t, test.expected, jobs)
		})
	}
}

func Test_latestJobsKeepsJobsAfterRetry(t *testing.T) {
	t.Parallel()

	first := &ViewJob{ID: 1, Stage: "test", Name: "unit"}
	retry := &ViewJob{ID: 2, Stage: "test", Name: "unit"}
	bridge := &ViewJob{ID: 3, Stage: "deploy", Name: "downstream"}

	assert.Equal(t, []*ViewJob{retry, bridge}, latestJobs([]*ViewJob{first, retry, bridge}))
}

func TestLatestJobsKeepsDistinctStageAndNamePairs(t *testing.T) {
	t.Parallel()

	first := &ViewJob{ID: 1, Stage: "ab", Name: "c"}
	second := &ViewJob{ID: 2, Stage: "a", Name: "bc"}
	jobs := []*ViewJob{first, second}

	assert.Equal(t, jobs, latestJobs(jobs))
}

func TestOrderJobsByStage(t *testing.T) {
	t.Parallel()

	deploy := &ViewJob{Stage: "deploy", Name: "production"}
	firstTest := &ViewJob{Stage: "test", Name: "unit"}
	secondTest := &ViewJob{Stage: "test", Name: "integration"}
	bridge := &ViewJob{Stage: "deploy", Name: "downstream", Kind: Bridge}
	unknown := &ViewJob{Stage: "extra", Name: "extra"}
	jobs := []*ViewJob{deploy, firstTest, unknown, secondTest, bridge}

	orderJobsByStage(jobs, []string{"test", "deploy"})

	assert.Equal(t, []*ViewJob{firstTest, secondTest, deploy, bridge, unknown}, jobs)
}

func TestOrderJobsByStageWithoutMetadata(t *testing.T) {
	t.Parallel()

	deploy := &ViewJob{Stage: "deploy", Name: "release"}
	test := &ViewJob{Stage: "test", Name: "unit"}
	bridge := &ViewJob{Stage: "deploy", Name: "downstream", Kind: Bridge}
	jobs := []*ViewJob{deploy, test, bridge}
	orderJobsByStage(jobs, nil)

	assert.Equal(t, []*ViewJob{deploy, bridge, test}, jobs)
}

func TestUpdateJobsRetriesStageLookup(t *testing.T) {
	previousPipelines := pipelines
	t.Cleanup(func() { pipelines = previousPipelines })
	pipelines = []gitlab.PipelineInfo{{ID: 42, IID: 7, ProjectID: 12}}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := gitlabtesting.NewTestClient(t)
		createdAt := time.Now()
		client.MockJobs.EXPECT().ListPipelineJobs(int64(12), int64(42), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "release", Stage: "deploy", CreatedAt: &createdAt},
				{ID: 2, Name: "unit", Stage: "test", CreatedAt: &createdAt},
				{ID: 3, Name: "publish", Stage: "deploy", CreatedAt: &createdAt},
			}, &gitlab.Response{}, nil).Times(8)
		client.MockJobs.EXPECT().ListPipelineBridges(int64(12), int64(42), gomock.Any(), gomock.Any()).
			Return(nil, &gitlab.Response{}, nil).Times(8)
		client.MockProjects.EXPECT().GetProject(int64(12), gomock.Any(), gomock.Any()).
			Return(&gitlab.Project{PathWithNamespace: "group/project"}, nil, nil).Times(2)
		gomock.InOrder(
			client.MockGraphQL.EXPECT().Do(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, assert.AnError),
			client.MockGraphQL.EXPECT().Do(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ gitlab.GraphQLQuery, response any, _ ...gitlab.RequestOptionFunc) (*gitlab.Response, error) {
					return nil, json.Unmarshal([]byte(`{"data":{"project":{"pipeline":{"stages":{"nodes":[{"name":"test"},{"name":"deploy"}]}}}}}`), response)
				}),
		)
		jobsCh := make(chan []*ViewJob)
		go updateJobs(ctx, tview.NewApplication(), jobsCh, nil, client.Client)

		readNames := func() []string {
			polled := <-jobsCh
			names := make([]string, 0, len(polled))
			for _, job := range polled {
				names = append(names, job.Name)
			}
			return names
		}
		for range 6 {
			require.Equal(t, []string{"release", "publish", "unit"}, readNames())
		}
		require.Equal(t, []string{"unit", "release", "publish"}, readNames())
		require.Equal(t, []string{"unit", "release", "publish"}, readNames())
	})
}

func TestUpdateJobsStopsRetryingStageLookup(t *testing.T) {
	previousPipelines := pipelines
	t.Cleanup(func() { pipelines = previousPipelines })
	pipelines = []gitlab.PipelineInfo{{ID: 42, IID: 7, ProjectID: 12}}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := gitlabtesting.NewTestClient(t)
		createdAt := time.Now()
		client.MockJobs.EXPECT().ListPipelineJobs(int64(12), int64(42), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "unit", Stage: "test", CreatedAt: &createdAt}}, &gitlab.Response{}, nil).AnyTimes()
		client.MockJobs.EXPECT().ListPipelineBridges(int64(12), int64(42), gomock.Any(), gomock.Any()).
			Return(nil, &gitlab.Response{}, nil).AnyTimes()
		client.MockProjects.EXPECT().GetProject(int64(12), gomock.Any(), gomock.Any()).
			Return(&gitlab.Project{PathWithNamespace: "group/project"}, nil, nil).Times(3)
		client.MockGraphQL.EXPECT().Do(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, assert.AnError).Times(3)

		jobsCh := make(chan []*ViewJob)
		go updateJobs(ctx, tview.NewApplication(), jobsCh, nil, client.Client)
		for range 20 {
			<-jobsCh
		}
	})
}

func Test_adjacentStages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc         string
		stage        string
		jobs         []*ViewJob
		expectedPrev string
		expectedNext string
	}{
		{
			desc:         "no jobs",
			stage:        "1",
			jobs:         []*ViewJob{},
			expectedPrev: "",
			expectedNext: "",
		},
		{
			desc:  "first stage",
			stage: "1",
			jobs: []*ViewJob{
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "2",
				},
			},
			expectedPrev: "1",
			expectedNext: "2",
		},
		{
			desc:  "mid stage",
			stage: "2",
			jobs: []*ViewJob{
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "2",
				},
				{
					Stage: "2",
				},
				{
					Stage: "3",
				},
			},
			expectedPrev: "1",
			expectedNext: "3",
		},
		{
			desc:  "last stage",
			stage: "3",
			jobs: []*ViewJob{
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "2",
				},
				{
					Stage: "2",
				},
				{
					Stage: "3",
				},
			},
			expectedPrev: "2",
			expectedNext: "3",
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			prev, next := adjacentStages(test.jobs, test.stage)
			assert.Equal(t, test.expectedPrev, prev)
			assert.Equal(t, test.expectedNext, next)
		})
	}
}

func Test_stageBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc                         string
		stage                        string
		jobs                         []*ViewJob
		expectedLower, expectedUpper int
	}{
		{
			"no jobs",
			"1",
			[]*ViewJob{},
			0, 0,
		},
		{
			"first stage",
			"1",
			[]*ViewJob{
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "2",
				},
			},
			0, 2,
		},
		{
			"mid stage",
			"2",
			[]*ViewJob{
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "2",
				},
				{
					Stage: "2",
				},
				{
					Stage: "3",
				},
			},
			3, 4,
		},
		{
			"last stage",
			"3",
			[]*ViewJob{
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "1",
				},
				{
					Stage: "2",
				},
				{
					Stage: "2",
				},
				{
					Stage: "3",
				},
			},
			5, 5,
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			lower, upper := stageBounds(test.jobs, test.stage)
			assert.Equal(t, test.expectedLower, lower)
			assert.Equal(t, test.expectedUpper, upper)
		})
	}
}

func Test_handleNavigation(t *testing.T) {
	t.Parallel()

	jobs := []*ViewJob{
		{
			Name:   "stage1-job1-really-long",
			Stage:  "stage1",
			Status: "success",
		},
		{
			Name:   "stage1-job2",
			Stage:  "stage1",
			Status: "success",
		},
		{
			Name:   "stage1-job3",
			Stage:  "stage1",
			Status: "success",
		},
		{
			Name:   "stage1-job4",
			Stage:  "stage1",
			Status: "failed",
		},
		{
			Name:   "stage2-job1",
			Stage:  "stage2",
			Status: "running",
		},
		{
			Name:   "stage2-job2",
			Stage:  "stage2",
			Status: "running",
		},
		{
			Name:   "stage2-job3",
			Stage:  "stage2",
			Status: "pending",
		},
		{
			Name:   "stage3-job1",
			Stage:  "stage3",
			Status: "manual",
		},
		{
			Name:   "stage3-job2",
			Stage:  "stage3",
			Status: "manual",
		},
	}
	tests := []struct {
		desc     string
		input    []*tcell.EventKey
		expected int
	}{
		{
			"do nothing",
			[]*tcell.EventKey{},
			0,
		},
		{
			"arrows down",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
			},
			3,
		},
		{
			"arrows down bottom boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
			},
			3,
		},
		{
			"arrows down bottom middle boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
			},
			6,
		},
		{
			"arrows down last (3rd) column bottom boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
			},
			8,
		},
		{
			"arrows down persistent depth bottom boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyLeft, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyLeft, 0, tcell.ModNone),
			},
			3,
		},
		{
			"arrows left boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyLeft, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyLeft, 0, tcell.ModNone),
			},
			0,
		},
		{
			"arrows up boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyUp, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyUp, 0, tcell.ModNone),
			},
			0,
		},
		{
			"arrows right boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone),
			},
			7,
		},
		{
			"hjkl down",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
			},
			3,
		},
		{
			"hjkl down bottom boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
			},
			3,
		},
		{
			"hjkl down bottom middle boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
			},
			6,
		},
		{
			"hjkl down last (3rd) column bottom boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
			},
			8,
		},
		{
			"hjkl down persistent depth bottom boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'h', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'h', tcell.ModNone),
			},
			3,
		},
		{
			"hjkl left boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'h', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'h', tcell.ModNone),
			},
			0,
		},
		{
			"hjkl up boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'k', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'k', tcell.ModNone),
			},
			0,
		},
		{
			"hjkl right boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone),
			},
			7,
		},
		{
			"G boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'G', tcell.ModNone),
			},
			3,
		},
		{
			"Gg boundary",
			[]*tcell.EventKey{
				tcell.NewEventKey(tcell.KeyRune, 'G', tcell.ModNone),
				tcell.NewEventKey(tcell.KeyRune, 'g', tcell.ModNone),
			},
			0,
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			var navi navigator
			for _, e := range test.input {
				navi.Navigate(jobs, normalizeViKeys(e))
			}
			assert.Equal(t, test.expected, navi.idx)
		})
	}
}

// Test_navigatorSurvivesPipelineSwitch verifies that the navigator does not
// panic with "index out of range" when applied to a smaller jobs slice than
// the one its idx/depth were last sized against — the crash reported in #8313
// when entering a child pipeline from a bridge job.
func Test_navigatorSurvivesPipelineSwitch(t *testing.T) {
	t.Parallel()

	parentJobs := []*ViewJob{
		{Name: "a1", Stage: "build", Status: "success"},
		{Name: "a2", Stage: "build", Status: "success"},
		{Name: "a3", Stage: "build", Status: "success"},
		{Name: "b1", Stage: "test", Status: "success"},
		{Name: "b2", Stage: "test", Status: "success"},
		{Name: "c1", Stage: "deploy", Status: "success"},
		{Name: "c2", Stage: "deploy", Status: "success"},
	}
	childJobs := []*ViewJob{
		{Name: "x1", Stage: "build", Status: "success"},
		{Name: "x2", Stage: "build", Status: "success"},
	}

	var navi navigator
	// Park the cursor at the last job of the parent (idx 6).
	navi.Navigate(parentJobs, tcell.NewEventKey(tcell.KeyRune, 'G', tcell.ModNone))
	navi.Navigate(parentJobs, tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone))
	navi.Navigate(parentJobs, tcell.NewEventKey(tcell.KeyRight, 0, tcell.ModNone))
	require.GreaterOrEqual(t, navi.idx, len(childJobs), "test setup: idx should exceed child size")

	// Without a reset, the next Navigate against childJobs would panic at
	// `jobs[n.idx].Stage`. The defensive clamp must keep us inside bounds.
	require.NotPanics(t, func() {
		got := navi.Navigate(childJobs, tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone))
		assert.NotNil(t, got)
	})
	assert.Less(t, navi.idx, len(childJobs))
}

func Test_pipelineInfo(t *testing.T) {
	t.Parallel()

	createdAt := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 8, 17, 12, 5, 0, 0, time.UTC)

	got := pipelineInfo(&gitlab.Pipeline{
		ID:        225,
		IID:       12,
		ProjectID: 777,
		Status:    "running",
		Source:    gitlab.PipelineSource("parent_pipeline"),
		Ref:       "main",
		SHA:       "2dc6aa325a317eda67812f05600bdf0fcdc70ab0",
		Name:      "child pipeline",
		WebURL:    "https://gitlab.com/OWNER/REPO/-/pipelines/225",
		CreatedAt: &createdAt,
		UpdatedAt: &updatedAt,
	})

	assert.Equal(t, int64(225), got.ID)
	assert.Equal(t, int64(777), got.ProjectID)
	assert.Equal(t, int64(12), got.IID)
	assert.Equal(t, "running", got.Status)
	assert.Equal(t, "parent_pipeline", got.Source)
	assert.Equal(t, "main", got.Ref)
	assert.Equal(t, "2dc6aa325a317eda67812f05600bdf0fcdc70ab0", got.SHA)
	assert.Equal(t, "child pipeline", got.Name)
	assert.Equal(t, "https://gitlab.com/OWNER/REPO/-/pipelines/225", got.WebURL)
	assert.Equal(t, &createdAt, got.CreatedAt)
	assert.Equal(t, &updatedAt, got.UpdatedAt)
}

func Test_curPipeline_emptyStack(t *testing.T) {
	// Cannot run in parallel: mutates the package-level `pipelines` global.
	pipelines = nil

	got, err := curPipeline()

	require.Error(t, err)
	assert.Equal(t, gitlab.PipelineInfo{}, got)
}

func Test_handleBridgeJobSelection_retargetsTraceAtDownstreamPipeline(t *testing.T) {
	// Cannot run in parallel: mutates the package-level view globals.
	t.Cleanup(func() {
		pipelines, curJob, jobs, modalVisible = nil, nil, nil, false
	})

	app := tview.NewApplication()
	pipelines = []gitlab.PipelineInfo{{ID: 10, ProjectID: 7}}
	require.Equal(t, int64(7), curProjectID(app), "precondition: viewing the parent")

	curJob = ViewJobFromBridge(&gitlab.Bridge{
		ID:                 55,
		Name:               "trigger-child",
		Status:             "success",
		DownstreamPipeline: &gitlab.PipelineInfo{ID: 20, ProjectID: 777},
	})
	navi := &navigator{idx: 3, depth: 2}
	forceUpdateCh := make(chan bool, 1)

	handleBridgeJobSelection(app, tview.NewPages(), forceUpdateCh, navi)

	assert.Equal(t, int64(777), curProjectID(app),
		"after descending, a trace must be fetched from the downstream project")
	assert.Nil(t, curJob, "selection is cleared so the child's first job is picked")
	assert.Equal(t, &navigator{}, navi, "cursor resets for the child's jobs slice")
	assert.True(t, <-forceUpdateCh, "the job list is refreshed for the child pipeline")

	pipelines = pipelines[:len(pipelines)-1]
	assert.Equal(t, int64(7), curProjectID(app))
}

func Test_inputCapture_ctrlSpaceIgnoresBridgeJobs(t *testing.T) {
	// Cannot run in parallel: mutates the package-level view globals.
	t.Cleanup(func() {
		pipelines, curJob, jobs, logsVisible, modalVisible = nil, nil, nil, false, false
	})
	pipelines = []gitlab.PipelineInfo{{ID: 10, ProjectID: 7}}
	jobs = nil
	curJob = &ViewJob{ID: 55, Name: "trigger-child", Kind: Bridge}
	logsVisible, modalVisible = false, false

	// No EXPECT() calls: any API request this key press makes fails the test.
	tc := gitlabtesting.NewTestClient(t)
	ios, _, _, _ := cmdtest.TestIOStreams()

	handler := inputCapture(
		t.Context(), tview.NewApplication(), tview.NewPages(), &navigator{},
		make(chan struct{}, 1), make(chan bool, 1),
		&options{io: ios}, tc.Client,
	)

	event := tcell.NewEventKey(tcell.KeyCtrlSpace, 0, tcell.ModNone)
	got := handler(event)

	// Assert on the returned event, not the absence of an API call: Suspend is
	// a no-op on an application that is not running, so the call never happens.
	assert.Same(t, event, got, "Ctrl+Space on a bridge job must not start a trace")
}

func Test_inputCapture_ctrlSShowsFullJobName(t *testing.T) {
	// Longer than the maxTitle columns a job box gives its title
	const longName = "build:integration:very-long-name"

	newHandler := func(t *testing.T, root *tview.Pages) func(*tcell.EventKey) *tcell.EventKey {
		t.Helper()

		tc := gitlabtesting.NewTestClient(t)
		ios, _, _, _ := cmdtest.TestIOStreams()
		return inputCapture(
			t.Context(), tview.NewApplication(), root, &navigator{},
			make(chan struct{}, 1), make(chan bool, 1),
			&options{io: ios}, tc.Client,
		)
	}

	// Cannot run in parallel: mutates the package-level view globals.
	selectJob := func(t *testing.T, job *ViewJob) {
		t.Helper()
		t.Cleanup(func() {
			pipelines, curJob, jobs, logsVisible, modalVisible = nil, nil, nil, false, false
		})
		pipelines = []gitlab.PipelineInfo{{ID: 10, ProjectID: 7}}
		// jobs stays nil so the key press cannot move the selection off job.
		jobs = nil
		curJob = job
		logsVisible, modalVisible = false, false
	}

	ctrlS := func() *tcell.EventKey {
		return tcell.NewEventKey(tcell.KeyCtrlS, 0, tcell.ModNone)
	}

	t.Run("opens a modal holding the untruncated name", func(t *testing.T) {
		selectJob(t, &ViewJob{ID: 55, Name: longName, Stage: "integration"})
		root := tview.NewPages()

		got := newHandler(t, root)(ctrlS())

		assert.Nil(t, got, "Ctrl+S is consumed by the modal")
		assert.True(t, modalVisible, "the view must stop redrawing behind the modal")
		require.True(t, root.HasPage(jobNamePage))

		screen := tcell.NewSimulationScreen("UTF-8")
		require.NoError(t, screen.Init())
		screen.SetSize(150, 30)
		root.SetRect(0, 0, 150, 30)
		root.Draw(screen)
		assert.Contains(t, screenText(screen), longName,
			"the modal shows the name the job box has to truncate")
	})

	t.Run("opens for a bridge job too", func(t *testing.T) {
		// Bridge names are truncated in exactly the same way as job names.
		selectJob(t, &ViewJob{ID: 55, Name: longName, Kind: Bridge})
		root := tview.NewPages()

		got := newHandler(t, root)(ctrlS())

		assert.Nil(t, got)
		assert.True(t, root.HasPage(jobNamePage))
	})

	t.Run("is ignored while another modal is open", func(t *testing.T) {
		selectJob(t, &ViewJob{ID: 55, Name: longName})
		modalVisible = true
		root := tview.NewPages()

		event := ctrlS()
		got := newHandler(t, root)(event)

		assert.Same(t, event, got, "Ctrl+S must not stack a modal on a modal")
		assert.False(t, root.HasPage(jobNamePage))
	})

	t.Run("is ignored when no job is selected", func(t *testing.T) {
		// curJob is nil until the first job list arrives, and between
		// descending into a child pipeline and its jobs being fetched.
		selectJob(t, nil)
		root := tview.NewPages()

		event := ctrlS()
		got := newHandler(t, root)(event)

		assert.Same(t, event, got)
		assert.False(t, root.HasPage(jobNamePage))
	})
}

func Test_curPipeline_tracksDescentIntoChildPipeline(t *testing.T) {
	// Cannot run in parallel: mutates the package-level `pipelines` global.
	t.Cleanup(func() { pipelines = nil })

	pipelines = []gitlab.PipelineInfo{{ID: 10, ProjectID: 7}}
	parent, err := curPipeline()
	require.NoError(t, err)
	assert.Equal(t, int64(7), parent.ProjectID)

	// A child pipeline in another project, as a multi-project trigger produces.
	pipelines = append(pipelines, gitlab.PipelineInfo{ID: 20, ProjectID: 777})
	child, err := curPipeline()
	require.NoError(t, err)
	assert.Equal(t, int64(20), child.ID)
	assert.Equal(t, int64(777), child.ProjectID)

	pipelines = pipelines[:len(pipelines)-1]
	back, err := curPipeline()
	require.NoError(t, err)
	assert.Equal(t, int64(10), back.ID)
	assert.Equal(t, int64(7), back.ProjectID)
}

func Test_logsPageKey(t *testing.T) {
	t.Parallel()

	t.Run("same name in different pipelines gets distinct keys", func(t *testing.T) {
		t.Parallel()

		parentJob := &ViewJob{ID: 100, Name: "build"}
		childJob := &ViewJob{ID: 200, Name: "build"}

		assert.NotEqual(t, logsPageKey(parentJob), logsPageKey(childJob))
	})

	t.Run("same job gets a stable key", func(t *testing.T) {
		t.Parallel()

		job := &ViewJob{ID: 100, Name: "build"}

		assert.Equal(t, logsPageKey(job), logsPageKey(&ViewJob{ID: 100, Name: "renamed"}))
	})

	t.Run("a retried job does not reuse the original job's cached page", func(t *testing.T) {
		t.Parallel()

		original := &ViewJob{ID: 100, Name: "build", Status: "failed"}
		retried := &ViewJob{ID: 101, Name: "build", Status: "running"}

		assert.NotEqual(t, logsPageKey(original), logsPageKey(retried))
	})
}

func Test_bracketEscaper(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc     string
		input    string
		expected string
	}{
		{
			desc:     "no brackets",
			input:    "simple text",
			expected: "simple text",
		},
		{
			desc:     "literal brackets [MASKED]",
			input:    "value is [MASKED]",
			expected: "value is [MASKED[]",
		},
		{
			desc:     "ANSI escape sequence preserved",
			input:    "\x1b[32;1mgreen text\x1b[0m",
			expected: "\x1b[32;1mgreen text\x1b[0m",
		},
		{
			desc:     "ANSI with literal brackets",
			input:    "\x1b[32;1m$ echo \"test\"\x1b[0m\nvalue is [MASKED]\n",
			expected: "\x1b[32;1m$ echo \"test\"\x1b[0m\nvalue is [MASKED[]\n",
		},
		{
			desc:     "multiple literal brackets",
			input:    "[MASKED] and [HIDDEN]",
			expected: "[MASKED[] and [HIDDEN[]",
		},
		{
			desc:     "complex trace with section markers",
			input:    "Compile complete.\n\x1b[32;1m$ echo \"MASKED variables's value is ${TEST_MASKED}\"\x1b[0m\nMASKED variables's value is [MASKED]\n",
			expected: "Compile complete.\n\x1b[32;1m$ echo \"MASKED variables's value is ${TEST_MASKED}\"\x1b[0m\nMASKED variables's value is [MASKED[]\n",
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			t.Parallel()

			var output strings.Builder
			escaper := &bracketEscaper{Writer: &output}

			n, err := escaper.Write([]byte(test.input))

			require.NoError(t, err)
			assert.Equal(t, len(test.input), n, "should return number of input bytes consumed")
			assert.Equal(t, test.expected, output.String())
		})
	}
}

func TestNormalizeCtrlM(t *testing.T) {
	t.Parallel()

	event := normalizeCtrlM(tcell.NewEventKey(tcell.KeyCtrlM, 0, tcell.ModNone))

	assert.Equal(t, tcell.KeyEnter, event.Key())
	assert.Equal(t, tcell.ModNone, event.Modifiers())
}

func TestNormalizeViKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		event *tcell.EventKey
		want  tcell.Key
	}{
		{name: "h moves left", event: tcell.NewEventKey(tcell.KeyRune, 'h', tcell.ModNone), want: tcell.KeyLeft},
		{name: "j moves down", event: tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone), want: tcell.KeyDown},
		{name: "k moves up", event: tcell.NewEventKey(tcell.KeyRune, 'k', tcell.ModNone), want: tcell.KeyUp},
		{name: "l moves right", event: tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone), want: tcell.KeyRight},
		{name: "other rune passes through", event: tcell.NewEventKey(tcell.KeyRune, 'x', tcell.ModNone), want: tcell.KeyRune},
		{name: "other key passes through", event: tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), want: tcell.KeyEnter},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, normalizeViKeys(test.event).Key())
		})
	}
}

func Test_inputCapture_viKeys(t *testing.T) {
	// Cannot run in parallel: mutates the package-level view globals.
	t.Cleanup(func() {
		pipelines, curJob, jobs, logsVisible, modalVisible = nil, nil, nil, false, false
	})
	pipelines = []gitlab.PipelineInfo{{ID: 10, ProjectID: 7}}
	jobs = nil
	curJob = &ViewJob{ID: 55, Name: "build", Kind: Job, Status: string(gitlab.Success)}

	tc := gitlabtesting.NewTestClient(t)
	ios, _, _, _ := cmdtest.TestIOStreams()
	handler := inputCapture(
		t.Context(), tview.NewApplication(), tview.NewPages(), &navigator{},
		make(chan struct{}, 1), make(chan bool, 1),
		&options{io: ios}, tc.Client,
	)

	modalVisible = true
	assert.Equal(t, tcell.KeyLeft, handler(tcell.NewEventKey(tcell.KeyRune, 'h', tcell.ModNone)).Key())
	assert.Equal(t, tcell.KeyDown, handler(tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone)).Key())
	assert.Equal(t, tcell.KeyUp, handler(tcell.NewEventKey(tcell.KeyRune, 'k', tcell.ModNone)).Key())
	assert.Equal(t, tcell.KeyRight, handler(tcell.NewEventKey(tcell.KeyRune, 'l', tcell.ModNone)).Key())

	modalVisible = false
	jobs = []*ViewJob{
		{ID: 1, Name: "build", Kind: Job, Stage: "build"},
		{ID: 2, Name: "lint", Kind: Job, Stage: "build"},
	}
	got := handler(tcell.NewEventKey(tcell.KeyRune, 'j', tcell.ModNone))
	assert.Equal(t, tcell.KeyDown, got.Key())
	assert.Equal(t, "lint", curJob.Name, "j still moves to the next job outside a modal")
}

// Test_bridgeWithoutDownstreamPipeline tests that we correctly handle bridge jobs
// without downstream pipelines (fixes crash in work item #7372)
func Test_bridgeWithoutDownstreamPipeline(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		bridge *gitlab.Bridge
	}{
		{
			name: "manual bridge without downstream pipeline",
			bridge: &gitlab.Bridge{
				ID:                 1,
				Name:               "trigger-job",
				Status:             "manual",
				Stage:              "deploy",
				DownstreamPipeline: nil, // This nil caused crash in #7372
			},
		},
		{
			name: "created bridge without downstream pipeline",
			bridge: &gitlab.Bridge{
				ID:                 2,
				Name:               "trigger-pipeline",
				Status:             "created",
				Stage:              "deploy",
				DownstreamPipeline: nil,
			},
		},
		{
			name: "skipped bridge without downstream pipeline",
			bridge: &gitlab.Bridge{
				ID:                 3,
				Name:               "conditional-trigger",
				Status:             "skipped",
				Stage:              "deploy",
				DownstreamPipeline: nil,
			},
		},
		{
			name: "bridge with downstream pipeline",
			bridge: &gitlab.Bridge{
				ID:     4,
				Name:   "active-trigger",
				Status: "success",
				Stage:  "deploy",
				DownstreamPipeline: &gitlab.PipelineInfo{
					ID:     123,
					Status: "running",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			viewJob := ViewJobFromBridge(tt.bridge)

			// Verify the ViewJob was created correctly
			assert.NotNil(t, viewJob)
			assert.Equal(t, tt.bridge.Name, viewJob.Name)
			assert.Equal(t, tt.bridge.Status, viewJob.Status)
			assert.Equal(t, Bridge, viewJob.Kind)
			assert.NotNil(t, viewJob.OriginalBridge)

			// Verify DownstreamPipeline state matches expectation
			if tt.bridge.DownstreamPipeline == nil {
				assert.Nil(t, viewJob.OriginalBridge.DownstreamPipeline,
					"Bridge job without downstream pipeline should have nil DownstreamPipeline")
			} else {
				assert.NotNil(t, viewJob.OriginalBridge.DownstreamPipeline,
					"Bridge job with downstream pipeline should have non-nil DownstreamPipeline")
			}
		})
	}
}

func TestPipelineViewHeaderShowsPipelineCreator(t *testing.T) {
	t.Parallel()

	createdAt := time.Now().Add(-2 * time.Hour)
	pipeline := &gitlab.Pipeline{
		ID:        225,
		CreatedAt: &createdAt,
		User:      &gitlab.BasicUser{Name: "Pipeline Creator", Username: "pipeline-creator"},
	}

	screen := tcell.NewSimulationScreen("UTF-8")
	require.NoError(t, screen.Init())
	t.Cleanup(screen.Fini)
	screen.SetSize(100, 10)
	root := newPipelineViewRoot(pipeline)
	root.SetRect(0, 0, 100, 10)
	root.Draw(screen)

	header, _, _ := strings.Cut(screenText(screen), "\n")
	assert.Contains(t, header, "Pipeline #225 triggered")
	assert.Contains(t, header, "by Pipeline Creator")
}

func TestCIView(t *testing.T) {
	createdAt, _ := time.Parse(time.RFC3339, "2025-10-28T16:52:39.000+01:00")

	type testCase struct {
		name           string
		cli            string
		setupMock      func(tc *gitlabtesting.TestClient)
		expectedOutput string
	}

	tests := []testCase{
		{
			name: "view ci pipeline on web for a given branch",
			cli:  "--web --branch foo",
			setupMock: func(tc *gitlabtesting.TestClient) {
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", gomock.Any(), gomock.Any()).
					Return(&gitlab.Pipeline{
						ID:        8,
						Ref:       "foo",
						SHA:       "2dc6aa325a317eda67812f05600bdf0fcdc70ab0",
						Status:    "created",
						WebURL:    "https://gitlab.com/OWNER/REPO/-/pipelines/225",
						CreatedAt: &createdAt,
					}, nil, nil)

				// GetPipelineWithFallback checks if pipeline has jobs
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(8), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{{ID: 1}}, nil, nil)
			},
			expectedOutput: "Opening gitlab.com/OWNER/REPO/-/pipelines/225 in your browser.\n",
		},
		{
			name: "view ci pipeline on web for a given pipeline id",
			cli:  "--web --pipelineid 5",
			setupMock: func(tc *gitlabtesting.TestClient) {
				tc.MockPipelines.EXPECT().
					GetPipeline("OWNER/REPO", int64(5), gomock.Any()).
					Return(&gitlab.Pipeline{
						ID:        5,
						WebURL:    "https://gitlab.com/OWNER/REPO/-/pipelines/5",
						CreatedAt: &createdAt,
						SHA:       "2dc6aa325a317eda67812f05600bdf0fcdc70ab0",
					}, nil, nil)
			},
			expectedOutput: "Opening gitlab.com/OWNER/REPO/-/pipelines/5 in your browser.\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testClient := gitlabtesting.NewTestClient(t)
			tc.setupMock(testClient)

			restoreCmd := run.SetPrepareCmd(func(cmd *exec.Cmd) run.Runnable {
				return &test.OutputStub{}
			})
			defer restoreCmd()

			exec := cmdtest.SetupCmdForTest(t, NewCmdView, true,
				cmdtest.WithGitLabClient(testClient.Client),
			)
			output, err := exec(tc.cli)

			if assert.NoErrorf(t, err, "error running command `ci view %s`: %v", tc.cli, err) {
				assert.Empty(t, output.String())
				assert.Equal(t, tc.expectedOutput, output.Stderr())
			}
		})
	}
}

func Test_jobsView_bracketedJobNames(t *testing.T) {
	// tview reads an unescaped "[production]" in a job name as a colour tag.
	const bracketed = "deploy-app[production]"
	require.LessOrEqual(t, tview.TaggedStringWidth("✔ "+bracketed), maxTitle,
		"fixture must be a name that measures as fitting before it is escaped")
	require.Greater(t, tview.TaggedStringWidth(tview.Escape("✔ "+bracketed)), maxTitle,
		"fixture must be a name that overflows the box once escaped")

	render := func(t *testing.T, selected string) map[string]string {
		t.Helper()
		t.Cleanup(func() {
			boxes, jobs, curJob, titleScroll = nil, nil, nil, titleScroller{}
		})

		viewJobs := []*ViewJob{
			{ID: 1, Name: bracketed, Stage: "deploy", Status: "success"},
			{ID: 2, Name: "short", Stage: "deploy", Status: "success"},
		}
		boxes = make(map[string]*tview.TextView)
		curJob = viewJobs[0]
		for _, j := range viewJobs {
			if j.Name == selected {
				curJob = j
			}
		}

		root := tview.NewPages()
		root.SetRect(0, 0, 90, 30)
		jobsCh := make(chan []*ViewJob, 1)
		jobsCh <- viewJobs
		jobsView(t.Context(), nil, jobsCh, make(chan struct{}), root, nil, new(int))

		titles := make(map[string]string, len(viewJobs))
		for _, j := range viewJobs {
			titles[j.Name] = boxes["jobs-"+j.Name].GetTitle()
		}
		return titles
	}

	t.Run("an unselected bracketed name is escaped for tview", func(t *testing.T) {
		titles := render(t, "short")

		assert.Equal(t, "✔ deploy-app[production[]", titles[bracketed],
			"the box holds the escaped name, which tview then has to truncate")
	})

	t.Run("a selected bracketed name scrolls instead of being truncated", func(t *testing.T) {
		titles := render(t, bracketed)

		assert.Equal(t, maxTitle, tview.TaggedStringWidth(titles[bracketed]),
			"the scrolled window fills the box exactly, so tview adds no ellipsis")
		assert.NotEqual(t, "✔ deploy-app[production[]", titles[bracketed],
			"the full name does not fit and must have been scrolled")
	})

	t.Run("a name that fits is left alone", func(t *testing.T) {
		titles := render(t, bracketed)

		assert.Equal(t, "✔ short", titles["short"])
	})
}

func Test_titleScroller(t *testing.T) {
	t.Parallel()

	t.Run("leaves a name that fits alone", func(t *testing.T) {
		t.Parallel()

		var s titleScroller
		s.follow("short")
		for range 5 {
			require.Equal(t, "short", s.scroll("short", 18))
		}
	})

	t.Run("scrolls a long name end to end and wraps", func(t *testing.T) {
		t.Parallel()

		var s titleScroller
		s.follow("job")
		// "abcdefgh" in a 4 column window: rest at the start, scroll one
		// column per redraw, rest at the end, then start over.
		want := []string{
			"abcd", "abcd", "abcd", "abcd", "abcd", "abcd", "abcd", "abcd",
			"bcde", "cdef", "defg",
			"efgh", "efgh", "efgh", "efgh", "efgh", "efgh", "efgh", "efgh",
			"abcd",
		}
		for i, w := range want {
			require.Equal(t, w, s.scroll("abcdefgh", 4), "redraw %d", i)
		}
	})

	t.Run("restarts when the selection moves", func(t *testing.T) {
		t.Parallel()

		var s titleScroller
		s.follow("job1")
		for range scrollPause + 1 {
			s.scroll("abcdefgh", 4)
		}
		require.NotEqual(t, "abcd", s.scroll("abcdefgh", 4))
		s.follow("job2")
		require.Equal(t, "abcd", s.scroll("abcdefgh", 4))
	})

	t.Run("counts runes, not bytes", func(t *testing.T) {
		t.Parallel()

		var s titleScroller
		s.follow("job")
		require.Equal(t, "über", s.scroll("überlang", 4))
	})

	t.Run("scrolls double-width runes by column, not rune count", func(t *testing.T) {
		t.Parallel()

		// Six double-width runes are 12 columns wide, so a 4 column window
		// holds two of them. A rune-counting window would take four runes
		// (8 columns) and overflow the box.
		var s titleScroller
		s.follow("job")
		name := "一二三四五六"
		want := []string{
			"一二", "一二", "一二", "一二", "一二", "一二", "一二", "一二",
			"二三", "三四", "四五",
			"五六", "五六", "五六", "五六", "五六", "五六", "五六", "五六",
			"一二",
		}
		for i, w := range want {
			got := s.scroll(name, 4)
			require.Equal(t, w, got, "redraw %d", i)
			require.LessOrEqual(t, runewidth.StringWidth(got), 4, "redraw %d overflows the window", i)
		}
	})

	t.Run("scrolls double-width emoji by column, not rune count", func(t *testing.T) {
		t.Parallel()

		// The fixture relies on these emoji being two columns wide; assert it
		// so a future runewidth table change fails here loudly instead of
		// silently skewing the frames below.
		require.Equal(t, 2, runewidth.RuneWidth('🚀'))
		require.Equal(t, 2, runewidth.RuneWidth('🔥'))

		var s titleScroller
		s.follow("job")
		name := "🚀🔥🚀🔥🚀🔥"
		want := []string{
			"🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥",
			"🔥🚀", "🚀🔥", "🔥🚀",
			"🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥", "🚀🔥",
			"🚀🔥",
		}
		for i, w := range want {
			got := s.scroll(name, 4)
			require.Equal(t, w, got, "redraw %d", i)
			require.LessOrEqual(t, runewidth.StringWidth(got), 4, "redraw %d overflows the window", i)
		}
	})

	t.Run("recovers when the window outgrows the offset", func(t *testing.T) {
		t.Parallel()

		// A job renamed, or a redraw at a narrower width, must not slice out
		// of range.
		s := titleScroller{jobName: "job", offset: 30}
		require.Equal(t, "efgh", s.scroll("abcdefgh", 4))
		// A box too narrow to hold anything stops scrolling rather than
		// slicing; tview cuts the title down to whatever fits.
		require.Equal(t, "abcdefgh", s.scroll("abcdefgh", 0))
	})
}
