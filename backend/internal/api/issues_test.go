package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	"github.com/robertobado/netsk8-navigator/backend/internal/config"
)

func TestRfc3339(t *testing.T) {
	if got := rfc3339(time.Time{}); got != "" {
		t.Errorf("zero time = %q, want empty", got)
	}
	tm := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := rfc3339(tm); got != "2026-01-02T03:04:05Z" {
		t.Errorf("got %q", got)
	}
}

func TestSortBySinceDesc(t *testing.T) {
	items := []issueItem{
		{Name: "old", Since: "2026-01-01T00:00:00Z"},
		{Name: "newest", Since: "2026-03-01T00:00:00Z"},
		{Name: "middle", Since: "2026-02-01T00:00:00Z"},
	}
	sortBySinceDesc(items)
	if items[0].Name != "newest" || items[1].Name != "middle" || items[2].Name != "old" {
		t.Errorf("order = %v", []string{items[0].Name, items[1].Name, items[2].Name})
	}
}

func TestContainerNames(t *testing.T) {
	p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web"}, {Name: "sidecar"}}}}
	got := containerNames(p)
	if len(got) != 2 || got[0] != "web" || got[1] != "sidecar" {
		t.Errorf("got %v", got)
	}
}

func TestPendingDetail(t *testing.T) {
	t.Run("waiting container reason wins", func(t *testing.T) {
		p := &corev1.Pod{Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}}}},
		}}
		reason, msg := pendingDetail(p)
		if reason != "ImagePullBackOff" || msg != "not found" {
			t.Errorf("got %q/%q", reason, msg)
		}
	})
	t.Run("unschedulable condition next", func(t *testing.T) {
		p := &corev1.Pod{Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "insufficient cpu"}},
		}}
		reason, msg := pendingDetail(p)
		if reason != "Unschedulable" || msg != "insufficient cpu" {
			t.Errorf("got %q/%q", reason, msg)
		}
	})
	t.Run("falls back to Pending", func(t *testing.T) {
		reason, _ := pendingDetail(&corev1.Pod{})
		if reason != "Pending" {
			t.Errorf("got %q", reason)
		}
	})
}

func TestFailedDetail(t *testing.T) {
	t.Run("terminated container reason and time", func(t *testing.T) {
		finishedAt := metav1.NewTime(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "OOMKilled", FinishedAt: finishedAt,
				}}}},
			},
		}
		reason, _, since := failedDetail(p)
		if reason != "OOMKilled" || !since.Equal(finishedAt.Time) {
			t.Errorf("got reason=%q since=%v", reason, since)
		}
	})
	t.Run("no signal falls back to Failed and creation time", func(t *testing.T) {
		created := metav1.NewTime(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: created}}
		reason, _, since := failedDetail(p)
		if reason != "Failed" || !since.Equal(created.Time) {
			t.Errorf("got reason=%q since=%v", reason, since)
		}
	})
}

func TestRunningContainerIssue(t *testing.T) {
	t.Run("not-ready waiting container reported", func(t *testing.T) {
		p := &corev1.Pod{Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Ready: false,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off"}},
			}},
		}}
		reason, msg, ok := runningContainerIssue(p)
		if !ok || reason != "CrashLoopBackOff" || msg != "back-off" {
			t.Errorf("got reason=%q msg=%q ok=%v", reason, msg, ok)
		}
	})
	t.Run("all containers ready is not an issue", func(t *testing.T) {
		p := &corev1.Pod{Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
		}}
		if _, _, ok := runningContainerIssue(p); ok {
			t.Error("expected ok=false for a fully ready pod")
		}
	})
	t.Run("not-ready but not waiting (e.g. still starting) is not an issue", func(t *testing.T) {
		p := &corev1.Pod{Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{Ready: false, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		}}
		if _, _, ok := runningContainerIssue(p); ok {
			t.Error("expected ok=false when not waiting")
		}
	})
}

func TestHandleIssues(t *testing.T) {
	s := newTestServer(t,
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pending-1", Namespace: "prod"},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "failed-1", Namespace: "prod"},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
		},
		&corev1.Pod{
			// Running pods with a crash-looping container never leave
			// Phase Running — this is the most common real-world failure,
			// and it must still surface as an issue.
			ObjectMeta: metav1.ObjectMeta{Name: "crashlooping-1", Namespace: "prod"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Ready: false,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason: "CrashLoopBackOff", Message: "back-off restarting failed container",
					}},
				}},
			},
		},
		&corev1.Pod{
			// A genuinely healthy Running pod (all containers Ready) is not an issue.
			ObjectMeta: metav1.ObjectMeta{Name: "healthy-1", Namespace: "prod"},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{Ready: true}},
			},
		},
		&corev1.Pod{
			// Terminating pods are neither pending nor failed — should be skipped.
			ObjectMeta: metav1.ObjectMeta{Name: "terminating-1", Namespace: "prod", DeletionTimestamp: &metav1.Time{Time: time.Now()}},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady"},
			}},
		},
	)
	rec := doRequest(t, s, "GET", "/api/contexts/test/issues", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Pending       []issueItem `json:"pending"`
		Failed        []issueItem `json:"failed"`
		NodesNotReady []issueItem `json:"nodesNotReady"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Pending) != 1 || out.Pending[0].Name != "pending-1" {
		t.Errorf("pending = %+v", out.Pending)
	}
	if len(out.Failed) != 2 {
		t.Fatalf("failed = %+v", out.Failed)
	}
	byName := map[string]issueItem{}
	for _, i := range out.Failed {
		byName[i.Name] = i
	}
	if byName["failed-1"].Reason != "Evicted" {
		t.Errorf("failed-1 reason = %+v", byName["failed-1"])
	}
	if byName["crashlooping-1"].Reason != "CrashLoopBackOff" {
		t.Errorf("crashlooping-1 = %+v", byName["crashlooping-1"])
	}
	if len(out.NodesNotReady) != 1 || out.NodesNotReady[0].Name != "node-1" || out.NodesNotReady[0].Reason != "KubeletNotReady" {
		t.Errorf("nodesNotReady = %+v", out.NodesNotReady)
	}
}

// TestHandleIssues_ClientForError covers handleIssues' own ClientFor error
// branch — fakeManager's ClientFor never errors, so newTestServer alone
// can't reach it; reuses portforward_test.go's clientForErrManager (same
// package, same established pattern for this exact gap).
func TestHandleIssues_ClientForError(t *testing.T) {
	cfg := config.NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	s := NewServer(clientForErrManager{newFakeManager()}, cfg, "")
	rec := doRequest(t, s, "GET", "/api/contexts/test/issues", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestHandleIssues_SupersededJobPodsAreDropped(t *testing.T) {
	failedAt := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	jobPod := func(name, job string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "stage", OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: job}}},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "sync",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 3, FinishedAt: metav1.Time{Time: failedAt}}},
			}}},
		}
	}
	cronJob := func(job string) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: job, Namespace: "stage", OwnerReferences: []metav1.OwnerReference{{Kind: "CronJob", Name: "sync"}}}}
	}
	retried := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "migrate", Namespace: "stage"},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	}
	s := newTestServer(t,
		jobPod("sync-old-abc", "sync-old"), cronJob("sync-old"),
		&batchv1.CronJob{
			ObjectMeta: metav1.ObjectMeta{Name: "sync", Namespace: "stage"},
			Status:     batchv1.CronJobStatus{LastSuccessfulTime: &metav1.Time{Time: failedAt.Add(time.Hour)}},
		},
		jobPod("migrate-x1", "migrate"), retried,
		jobPod("report-1", "report"),
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "report", Namespace: "stage"}},
	)
	rec := doRequest(t, s, "GET", "/api/contexts/test/issues", "")
	var out struct {
		Failed []issueItem `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Failed) != 1 || out.Failed[0].Name != "report-1" {
		t.Fatalf("only the still-failing Job's pod should remain, got %+v", out.Failed)
	}
	if out.Failed[0].Message != "container sync exited with code 3" {
		t.Errorf("message = %q, want the exit code", out.Failed[0].Message)
	}
}

// withLogs: each failed pod carries the tail of the container that exited
// non-zero — the previous instance of a crash-looping one, the current one of
// a pod that stays failed — and get_issues without it reads no logs at all.
func TestMCPGetIssues_WithLogs(t *testing.T) {
	crashLoop := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "prod"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "proxy"}, {Name: "api"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "proxy", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "api", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
		}},
	}
	failedJobPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "migrate-x", Namespace: "prod"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "migrate"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "migrate", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2}}},
		}},
	}
	s := newTestServer(t, crashLoop, failedJobPod)
	var reads []string
	fakeClient(t, s).PrependReactor("get", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		ga, ok := a.(ktesting.GenericActionImpl)
		if !ok || a.GetSubresource() != "log" {
			return false, nil, nil
		}
		o, _ := ga.Value.(*corev1.PodLogOptions)
		reads = append(reads, fmt.Sprintf("%s previous=%v tail=%d", o.Container, o.Previous, *o.TailLines))
		return true, &runtime.Unknown{Raw: []byte("starting\npanic: " + o.Container + " exploded\n")}, nil
	})
	enableMCP(s, false)
	session := mcpConnect(t, s)

	if _, isErr := toolText(t, session, "get_issues", map[string]any{"context": "test"}); isErr || len(reads) != 0 {
		t.Fatalf("plain get_issues read logs: %v", reads)
	}
	text, isErr := toolText(t, session, "get_issues", map[string]any{"context": "test", "withLogs": true})
	if isErr {
		t.Fatal(text)
	}
	var got struct {
		Failed []issueItemShape `json:"failed"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	byName := map[string]*podLogTail{}
	for _, it := range got.Failed {
		byName[it.Name] = it.LastLogs
	}
	if l := byName["api-1"]; l == nil || l.Container != "api" || !l.Previous || len(l.Lines) != 2 || l.Lines[1] != "panic: api exploded" {
		t.Errorf("crash loop tail = %+v", l)
	}
	if l := byName["migrate-x"]; l == nil || l.Container != "migrate" || l.Previous || len(l.Lines) != 2 {
		t.Errorf("failed pod tail = %+v", l)
	}
	sort.Strings(reads)
	if want := []string{"api previous=true tail=3", "migrate previous=false tail=3"}; !reflect.DeepEqual(reads, want) {
		t.Errorf("log reads = %v, want %v", reads, want)
	}
}

func TestCrashedContainer(t *testing.T) {
	evicted := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}}
	if _, _, ok := crashedContainer(evicted); ok {
		t.Error("an evicted pod has no crashed container")
	}
	initFailed := &corev1.Pod{Status: corev1.PodStatus{
		InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}},
		ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}}},
	}}
	if name, prev, ok := crashedContainer(initFailed); !ok || name != "init" || prev {
		t.Errorf("got %s previous=%v ok=%v, want the failed init container", name, prev, ok)
	}
}

func TestVolumeIssues(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { tm := metav1.NewTime(now.Add(-d)); return &tm }
	pv := func(name string, phase corev1.PersistentVolumePhase, transition *metav1.Time, src corev1.PersistentVolumeSource) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(now.Add(-400 * 24 * time.Hour))},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource:        src,
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
				ClaimRef:                      &corev1.ObjectReference{Namespace: "media", Name: "old-data"},
			},
			Status: corev1.PersistentVolumeStatus{Phase: phase, LastPhaseTransitionTime: transition},
		}
	}
	nfs := corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "10.0.0.190", Path: "/mnt/a"}}
	smb := corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "smb.csi.k8s.io", VolumeHandle: "//nas/a"}}
	nfsCSI := corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io", VolumeHandle: "h"}}
	installed := map[string]bool{"nfs.csi.k8s.io": true}

	cases := []struct {
		name, wantReason, wantIn string
		pv                       *corev1.PersistentVolume
		drivers                  map[string]bool
	}{
		{"released long ago", "Released", "released for 196d, reclaim Retain", pv("a", corev1.VolumeReleased, at(196*24*time.Hour), nfs), installed},
		{"released yesterday is still fine", "", "", pv("b", corev1.VolumeReleased, at(24*time.Hour), nfs), installed},
		{"released, age unknown", "Released", "released for an unknown time", pv("c", corev1.VolumeReleased, nil, nfs), installed},
		{"released yesterday, driver gone", "CSIDriverMissing", "CSI driver smb.csi.k8s.io is not installed", pv("d", corev1.VolumeReleased, at(24*time.Hour), smb), installed},
		{"bound, driver gone", "CSIDriverMissing", "was media/old-data", pv("e", corev1.VolumeBound, nil, smb), installed},
		{"bound, driver present", "", "", pv("f", corev1.VolumeBound, nil, nfsCSI), installed},
		{"driver list unreadable: no guess", "", "", pv("g", corev1.VolumeBound, nil, smb), nil},
		{"failed", "VolumeFailed", "nfs 10.0.0.190:/mnt/a", pv("h", corev1.VolumeFailed, nil, nfs), installed},
	}
	for _, tc := range cases {
		it, ok := volumeIssue(tc.pv, tc.drivers, now)
		if tc.wantReason == "" {
			if ok {
				t.Errorf("%s: flagged as %+v", tc.name, it)
			}
			continue
		}
		if !ok || it.Reason != tc.wantReason || it.Kind != "pv" || !strings.Contains(it.Message, tc.wantIn) {
			t.Errorf("%s: got %+v (ok=%v), want reason %s with %q", tc.name, it, ok, tc.wantReason, tc.wantIn)
		}
	}
}

// End to end: the feed lists the leftover PV, with the drivers read from
// CSIDriver objects and CSINodes.
func TestHandleIssues_Volumes(t *testing.T) {
	gone := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-smb"},
		Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "smb.csi.k8s.io", VolumeHandle: "//nas/a"}}},
		Status:     corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	viaNode := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-nfs"},
		Spec:       corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io", VolumeHandle: "h"}}},
		Status:     corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	node := &storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: "nfs.csi.k8s.io", NodeID: "n1"}}}}
	s := newTestServer(t, gone, viaNode, node)
	rec := doRequest(t, s, http.MethodGet, "/api/contexts/test/issues", "")
	var got struct {
		Volumes []issueItem `json:"volumes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Volumes) != 1 || got.Volumes[0].Name != "pv-smb" || got.Volumes[0].Reason != "CSIDriverMissing" {
		t.Errorf("volumes = %+v", got.Volumes)
	}
}
