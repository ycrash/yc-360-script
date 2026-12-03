package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInspector lets every branch run without a real process table.
type fakeInspector struct {
	titles          bool
	byPID           map[int]string
	byNamespacedPID map[int]string
	seesForeign     bool
	container       bool
	parentStart     map[int]time.Time
}

func (f fakeInspector) titlesReadable() bool { return f.titles }

func (f fakeInspector) title(_ context.Context, pid int) (string, bool) {
	title, ok := f.byPID[pid]

	return title, ok
}

func (f fakeInspector) canSeeForeignProcesses(context.Context) bool { return f.seesForeign }

func (f fakeInspector) inContainer() bool { return f.container }

func (f fakeInspector) titleByNamespacedPID(_ context.Context, pid int) (string, bool) {
	title, ok := f.byNamespacedPID[pid]

	return title, ok
}

func (f fakeInspector) parentStartTime(_ context.Context, pid int) (time.Time, bool) {
	at, ok := f.parentStart[pid]

	return at, ok
}

// hangingInspector's title and parent reads return fakeInspector's answer only once
// their context has ended, as a ps that never exits is stopped.
type hangingInspector struct {
	fakeInspector

	// deadlines receives the context's deadline the first hanging read saw.
	deadlines chan time.Time
}

func (h hangingInspector) title(ctx context.Context, pid int) (string, bool) {
	h.wait(ctx)

	return h.fakeInspector.title(ctx, pid)
}

func (h hangingInspector) parentStartTime(ctx context.Context, pid int) (time.Time, bool) {
	h.wait(ctx)

	return h.fakeInspector.parentStartTime(ctx, pid)
}

func (h hangingInspector) wait(ctx context.Context) {
	if h.deadlines != nil {
		deadline, _ := ctx.Deadline()

		select {
		case h.deadlines <- deadline:
		default:
		}
	}

	<-ctx.Done()
}

// shortContext ends long before the check's own limit, so a test of the limit
// does not wait for it.
func shortContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	t.Cleanup(cancel)

	return ctx
}

// baseInspector is an ordinary runner: titles readable, foreign processes
// visible, not containerised.
func baseInspector() fakeInspector {
	return fakeInspector{titles: true, seesForeign: true, byPID: map[int]string{}}
}

// tcpFacts: the server reports our backend at PID 163 from 172.19.0.3:35484.
func tcpFacts() sameHostFacts {
	return sameHostFacts{
		backendPID: "163",
		role:       "postgres",
		database:   "postgres",
		clientAddr: "172.19.0.3",
		clientPort: "35484",
		serverAddr: "172.19.0.2",
	}
}

func TestParseBackendTitle(t *testing.T) {
	tests := []struct {
		name  string
		title string
		want  parsedTitle
		ok    bool
	}{
		{
			name:  "TCP client, as measured on the fixture",
			title: "postgres: postgres postgres 172.19.0.3(35484) SELECT",
			want:  parsedTitle{role: "postgres", database: "postgres", addr: "172.19.0.3", port: "35484"},
			ok:    true,
		},
		{
			name:  "unix socket client",
			title: "postgres: postgres postgres [local] SELECT",
			want:  parsedTitle{role: "postgres", database: "postgres", local: true},
			ok:    true,
		},
		{
			name: "update_process_title=off keeps the fixed part",
			// Only the trailing activity stops updating, which is why the match
			// never reads it.
			title: "postgres: postgres postgres [local] ",
			want:  parsedTitle{role: "postgres", database: "postgres", local: true},
			ok:    true,
		},
		{
			name:  "cluster-name prefix, as Debian packaging writes it",
			title: "postgres: 17/main: ycrash_monitor orders_db 10.0.4.9(35484) idle",
			want: parsedTitle{
				role: "ycrash_monitor", database: "orders_db",
				addr: "10.0.4.9", port: "35484",
			},
			ok: true,
		},
		{
			name:  "a background worker is not a client backend",
			title: "postgres: checkpointer",
			ok:    false,
		},
		{
			name:  "an unrelated process at the same PID",
			title: "/usr/bin/containerd-shim-runc-v2 -namespace moby",
			ok:    false,
		},
		{
			name:  "a kernel thread reads as an empty command line",
			title: "",
			ok:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseBackendTitle(tt.title)
			require.Equal(t, tt.ok, ok)

			if tt.ok {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestSameHostYesFromTheTitleMatch(t *testing.T) {
	sys := baseInspector()
	sys.byPID[163] = "postgres: postgres postgres 172.19.0.3(35484) SELECT"

	got := checkSameHost(context.Background(), tcpFacts(), sys)

	assert.Equal(t, OnDBHostYes, got.verdict)
	assert.Equal(t, confirmedByBackendPID, got.by)
	assert.Empty(t, got.reason, "a yes carries no reason")
}

func TestSameHostRejectsAPIDCollisionOnUserAndDatabaseAlone(t *testing.T) {
	sys := baseInspector()
	sys.byPID[163] = "postgres: postgres postgres 127.0.0.1(51000) idle"

	got := checkSameHost(context.Background(), tcpFacts(), sys)

	require.False(t, sys.container, "not containerised, so the container check does not apply")
	assert.Equal(t, OnDBHostNo, got.verdict,
		"same role and database, different endpoint - a local cluster of the runner's own")
	assert.Equal(t, hostReasonTitleMismatch, got.reason)
}

func TestSameHostAcceptsALocalPoolerWhereBothSidesAgree(t *testing.T) {
	facts := tcpFacts()
	facts.clientAddr, facts.clientPort = "127.0.0.1", "6432"

	sys := baseInspector()
	sys.byPID[163] = "postgres: postgres postgres 127.0.0.1(6432) SELECT"

	assert.Equal(t, OnDBHostYes, checkSameHost(context.Background(), facts, sys).verdict)
}

func TestSameHostSocketTitleNeedsTheServerToAgreeItIsASocket(t *testing.T) {
	facts := tcpFacts()

	sys := baseInspector()
	sys.byPID[163] = "postgres: postgres postgres [local] SELECT"

	got := checkSameHost(context.Background(), facts, sys)

	assert.Equal(t, OnDBHostNo, got.verdict,
		"the server reported a TCP client, so a [local] title is somebody else's backend")
	assert.Equal(t, hostReasonTitleMismatch, got.reason)
}

func TestSameHostSocketCaseMatchesWhenBothSidesSaySocket(t *testing.T) {
	facts := tcpFacts()
	facts.clientAddr, facts.clientPort = "", ""

	sys := baseInspector()
	sys.byPID[163] = "postgres: postgres postgres [local] SELECT"

	assert.Equal(t, OnDBHostYes, checkSameHost(context.Background(), facts, sys).verdict)
}

func TestSameHostAbsentPID(t *testing.T) {
	tests := []struct {
		name        string
		seesForeign bool
		container   bool
		wantVerdict string
		wantReason  string
	}{
		{
			name:        "absent, foreign processes visible, no container - genuinely remote",
			seesForeign: true,
			wantVerdict: OnDBHostNo,
			wantReason:  hostReasonPIDAbsent,
		},
		{
			name:        "hidepid: absence proves nothing",
			seesForeign: false,
			wantVerdict: OnDBHostUnknown,
			wantReason:  hostReasonProcRestricted,
		},
		{
			name:        "the agent is in a container",
			seesForeign: true,
			container:   true,
			wantVerdict: OnDBHostUnknown,
			wantReason:  hostReasonContainer,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := baseInspector()
			sys.seesForeign, sys.container = tt.seesForeign, tt.container

			got := checkSameHost(context.Background(), tcpFacts(), sys)

			assert.Equal(t, tt.wantVerdict, got.verdict)
			assert.Equal(t, tt.wantReason, got.reason)
			assert.NotEmpty(t, got.reason, "a reason is mandatory whenever the verdict is not yes")
		})
	}
}

func TestSameHostFindsTheBackendThroughAPIDNamespace(t *testing.T) {
	sys := baseInspector()
	sys.byNamespacedPID = map[int]string{
		163: "postgres: postgres postgres 172.19.0.3(35484) SELECT",
	}

	got := checkSameHost(context.Background(), tcpFacts(), sys)

	assert.Equal(t, OnDBHostYes, got.verdict)
	assert.Equal(t, confirmedByBackendPIDNSpid, got.by)
}

func TestSameHostRejectsTheRootNamespaceCollisionAndStillFindsTheRealBackend(t *testing.T) {
	sys := baseInspector()
	sys.byPID[163] = ""
	sys.byNamespacedPID = map[int]string{
		163: "postgres: postgres postgres 172.19.0.3(35484) SELECT",
	}

	got := checkSameHost(context.Background(), tcpFacts(), sys)

	assert.Equal(t, OnDBHostYes, got.verdict)
	assert.Equal(t, confirmedByBackendPIDNSpid, got.by,
		"the bare PID was visible but empty; the namespace scan found the real one")
}

func TestSameHostContainerisedAgentWithAForeignTitleIsUnknownNotNo(t *testing.T) {
	sys := baseInspector()
	sys.container = true
	sys.byPID[163] = "/usr/local/bin/some-sidecar --serve"

	got := checkSameHost(context.Background(), tcpFacts(), sys)

	assert.Equal(t, OnDBHostUnknown, got.verdict)
	assert.Equal(t, hostReasonContainer, got.reason)
}

func TestSameHostUnreadBackendPID(t *testing.T) {
	facts := tcpFacts()
	facts.backendPID = ""

	got := checkSameHost(context.Background(), facts, baseInspector())

	assert.Equal(t, OnDBHostUnknown, got.verdict)
	assert.Equal(t, hostReasonBackendPIDUnread, got.reason)
}

func TestSameHostTitleFreeStartTimeTest(t *testing.T) {
	start := time.Date(2026, 8, 26, 9, 41, 23, 0, time.UTC)

	facts := tcpFacts()
	facts.postmasterStart = start.Format(timestampLayout)

	t.Run("within tolerance is a yes", func(t *testing.T) {
		sys := baseInspector()
		sys.titles = false
		sys.parentStart = map[int]time.Time{163: start.Add(-time.Second)}

		got := checkSameHost(context.Background(), facts, sys)

		assert.Equal(t, OnDBHostYes, got.verdict)
		assert.Equal(t, confirmedByPostmasterStart, got.by)
	})

	t.Run("outside tolerance is unknown, never no", func(t *testing.T) {
		sys := baseInspector()
		sys.titles = false
		sys.parentStart = map[int]time.Time{163: start.Add(time.Hour)}

		got := checkSameHost(context.Background(), facts, sys)

		assert.Equal(t, OnDBHostUnknown, got.verdict,
			"a disagreeing clock is not positive evidence of absence")
		assert.Equal(t, hostReasonPlatformNoTitles, got.reason)
	})

	t.Run("no parent reading at all is unknown", func(t *testing.T) {
		sys := baseInspector()
		sys.titles = false

		got := checkSameHost(context.Background(), facts, sys)

		assert.Equal(t, OnDBHostUnknown, got.verdict)
		assert.Equal(t, hostReasonPlatformNoTitles, got.reason)
	})
}

func TestSameHostEvidenceIsRecordedNotActedOn(t *testing.T) {
	facts := tcpFacts()
	facts.dialedSocket = true
	facts.logDirect = true
	facts.serverAddr = ""

	sys := baseInspector()

	got := checkSameHost(context.Background(), facts, sys)

	assert.Equal(t, []string{evidenceClientSocket, evidenceInetServerNull, evidenceLogFile},
		got.evidence, "sorted, so the row is stable across runs")
	assert.Equal(t, OnDBHostNo, got.verdict,
		"three supporting signals and still a no: evidence never moves the verdict")
}

func TestSameHostAlwaysPairsANonYesWithAReason(t *testing.T) {
	facts := tcpFacts()

	for _, sys := range []fakeInspector{
		baseInspector(),
		{titles: true, seesForeign: false},
		{titles: true, seesForeign: true, container: true},
		{titles: false},
		{titles: true, seesForeign: true, byPID: map[int]string{163: "/usr/sbin/sshd -D"}},
	} {
		got := checkSameHost(context.Background(), facts, sys)

		if got.verdict == OnDBHostYes {
			assert.Empty(t, got.reason)

			continue
		}

		assert.NotEmpty(t, got.reason, "verdict %q carried no reason", got.verdict)
		assert.Empty(t, got.by, "only a yes names the test that produced it")
	}
}

func TestApplyOnDBHostDeclaration(t *testing.T) {
	tests := []struct {
		name             string
		verdict          string
		by               string
		reason           string
		declared         bool
		wantVerdict      string
		wantBy           string
		wantReason       string
		wantContradicted bool
	}{
		{
			name:        "no declaration leaves an unknown alone",
			verdict:     OnDBHostUnknown,
			reason:      hostReasonNoConnection,
			wantVerdict: OnDBHostUnknown,
			wantReason:  hostReasonNoConnection,
		},
		{
			name:        "the declaration decides what the probe left unknown",
			verdict:     OnDBHostUnknown,
			reason:      hostReasonNoConnection,
			declared:    true,
			wantVerdict: OnDBHostYes,
			wantBy:      confirmedByConfigured,
		},
		{
			name:        "a measured yes keeps the test that produced it",
			verdict:     OnDBHostYes,
			by:          confirmedByBackendPID,
			declared:    true,
			wantVerdict: OnDBHostYes,
			wantBy:      confirmedByBackendPID,
		},
		{
			name:             "a measured no beats the declaration and reports the disagreement",
			verdict:          OnDBHostNo,
			reason:           hostReasonPIDAbsent,
			declared:         true,
			wantVerdict:      OnDBHostNo,
			wantReason:       hostReasonPIDAbsent,
			wantContradicted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Metadata{AgentOnDBHost: tt.verdict, AgentOnDBHostBy: tt.by, AgentOnDBHostReason: tt.reason}

			contradicted := applyOnDBHostDeclaration(&m, tt.declared)

			assert.Equal(t, tt.wantVerdict, m.AgentOnDBHost)
			assert.Equal(t, tt.wantBy, m.AgentOnDBHostBy)
			assert.Equal(t, tt.wantReason, m.AgentOnDBHostReason)
			assert.Equal(t, tt.wantContradicted, contradicted)

			if m.AgentOnDBHost != OnDBHostYes {
				assert.NotEmpty(t, m.AgentOnDBHostReason, "a reason is mandatory whenever the verdict is not yes")
			}
		})
	}
}

func TestApplyOnDBHostDeclarationIsIdempotent(t *testing.T) {
	m := Metadata{AgentOnDBHost: OnDBHostUnknown, AgentOnDBHostReason: hostReasonNoConnection}

	require.False(t, applyOnDBHostDeclaration(&m, true))
	once := m

	require.False(t, applyOnDBHostDeclaration(&m, true))
	assert.Equal(t, once, m)
}

func TestHostArtifactsDecision(t *testing.T) {
	for verdict, want := range map[string]string{
		OnDBHostYes:     HostArtifactsCaptured,
		OnDBHostNo:      HostArtifactsSkipped,
		OnDBHostUnknown: HostArtifactsSkipped,
	} {
		assert.Equal(t, want, hostArtifactsDecision(Metadata{AgentOnDBHost: verdict}), verdict)
	}
}

func TestHostCaptureHintCoversEveryReason(t *testing.T) {
	for _, reason := range []string{
		hostReasonNoConnection,
		hostReasonBackendPIDUnread,
		hostReasonContainer,
		hostReasonProcRestricted,
		hostReasonPlatformNoTitles,
		hostReasonPIDAbsent,
		hostReasonTitleMismatch,
		hostReasonProbeTimeout,
	} {
		assert.NotEmpty(t, HostCaptureHint(reason), "reason %q has no line for the agent log", reason)
	}

	assert.Empty(t, HostCaptureHint(""), "a yes carries no reason and needs no hint")
}

func TestHostCaptureHintSomeConnectedChangesOnlyNoConnection(t *testing.T) {
	for _, reason := range []string{
		hostReasonBackendPIDUnread,
		hostReasonContainer,
		hostReasonProcRestricted,
		hostReasonPlatformNoTitles,
		hostReasonPIDAbsent,
		hostReasonTitleMismatch,
		hostReasonProbeTimeout,
		"",
	} {
		assert.Equal(t, HostCaptureHint(reason), HostCaptureHintSomeConnected(reason), "reason %q", reason)
	}

	hint := HostCaptureHintSomeConnected(hostReasonNoConnection)
	assert.Contains(t, hint, "though others opened")
	assert.NotContains(t, hint, "is down", "the database answered on the other connections")
}

func TestSameHostCheckRunsOutOfTimeAsUnknown(t *testing.T) {
	sys := hangingInspector{fakeInspector: fakeInspector{titles: false}}

	facts := tcpFacts()
	facts.postmasterStart = "2026-08-04T09:00:00.000Z"

	start := time.Now()
	got := checkSameHost(shortContext(t), facts, sys)

	assert.Less(t, time.Since(start), 5*time.Second, "the check returns when its time is up")
	assert.Equal(t, OnDBHostUnknown, got.verdict)
	assert.Equal(t, hostReasonProbeTimeout, got.reason, "not platform_no_titles: the read never answered")
	assert.Empty(t, got.by)
}

func TestSameHostNoReachedAfterTheTimeRanOutIsNotTrusted(t *testing.T) {
	sys := hangingInspector{fakeInspector: baseInspector()}

	got := checkSameHost(shortContext(t), tcpFacts(), sys)

	assert.Equal(t, OnDBHostUnknown, got.verdict,
		"the title read was cut short, so an absent backend is not pid_absent")
	assert.Equal(t, hostReasonProbeTimeout, got.reason)
}

func TestSameHostMatchReadAfterTheTimeRanOutIsNotTaken(t *testing.T) {
	sys := hangingInspector{fakeInspector: baseInspector()}
	sys.byPID[163] = "postgres: postgres postgres 172.19.0.3(35484) SELECT"

	got := checkSameHost(shortContext(t), tcpFacts(), sys)

	assert.Equal(t, OnDBHostUnknown, got.verdict, "the check had already run out of time")
	assert.Equal(t, hostReasonProbeTimeout, got.reason)
}

// unstoppableInspector's title read ignores its context, as a /proc read of a
// process whose memory is locked does.
type unstoppableInspector struct {
	fakeInspector

	release chan struct{}
}

func (u unstoppableInspector) title(context.Context, int) (string, bool) {
	<-u.release

	return "", false
}

func TestSameHostCheckReturnsAtItsLimitThoughAReadCannotStop(t *testing.T) {
	sys := unstoppableInspector{fakeInspector: baseInspector(), release: make(chan struct{})}
	t.Cleanup(func() { close(sys.release) })

	start := time.Now()
	got := checkSameHost(shortContext(t), tcpFacts(), sys)

	assert.Less(t, time.Since(start), 5*time.Second, "the caller is not kept waiting on the read")
	assert.Equal(t, OnDBHostUnknown, got.verdict)
	assert.Equal(t, hostReasonProbeTimeout, got.reason)
}

func TestCollectStopsTheSameHostCheckWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m := Collect(ctx, healthyQuerier(), testTarget(), testAgentNow)

	assert.Equal(t, "48211", m.BackendPID, "the facts were read, so only the check was cut short")
	assert.Equal(t, OnDBHostUnknown, m.AgentOnDBHost)
	assert.Equal(t, hostReasonProbeTimeout, m.AgentOnDBHostReason)
}

func TestSameHostCheckHasALimitOfItsOwn(t *testing.T) {
	sys := hangingInspector{fakeInspector: fakeInspector{titles: false}, deadlines: make(chan time.Time, 1)}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	facts := tcpFacts()
	facts.postmasterStart = "2026-08-04T09:00:00.000Z"

	start := time.Now()
	got := checkSameHost(ctx, facts, sys)

	select {
	case deadline := <-sys.deadlines:
		assert.WithinDuration(t, start.Add(sameHostTimeout), deadline, time.Second,
			"the process read is bounded though the caller set no deadline")
	case <-time.After(5 * time.Second):
		t.Fatal("the process read never ran")
	}
	assert.Equal(t, hostReasonProbeTimeout, got.reason, "a check stopped by its caller has no answer either")
}

func TestCollectSameHostAlwaysSettlesHostArtifacts(t *testing.T) {
	m := Metadata{}
	collectSameHost(context.Background(), &m, Target{}, baseInspector())

	assert.Equal(t, OnDBHostUnknown, m.AgentOnDBHost,
		"no backend pid was read, so the probe has nothing to look for")
	assert.NotEmpty(t, m.HostArtifacts,
		"a blank row would leave a bundle unable to say whether host files were meant to be there")
	assert.Equal(t, HostArtifactsSkipped, m.HostArtifacts)
}
