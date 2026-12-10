package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/robertobado/netsk8-navigator/backend/internal/kube"
)

// issueItem is one unhealthy resource surfaced in an overview carousel.
type issueItem struct {
	Kind       string   `json:"kind"` // pod | node | pv
	Namespace  string   `json:"namespace,omitempty"`
	Name       string   `json:"name"`
	Since      string   `json:"since"` // when it entered the state (RFC3339)
	Reason     string   `json:"reason"`
	Message    string   `json:"message"`
	Containers []string `json:"containers,omitempty"` // pods only, so the drawer can stream logs/exec
}

// handleIssues: GET /api/contexts/{ctx}/issues
// Pending & failed pods plus not-ready nodes, each with reason/detail/since, in a
// single pass over one pod List + one node List (no per-item event lookups).
func (s *Server) handleIssues(w http.ResponseWriter, r *http.Request) {
	client, err := s.mgr.ClientFor(r.PathValue("ctx"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := reqCtx(r)
	defer cancel()

	pending, failed := collectPodIssues(ctx, client)
	nodesNotReady := collectNodeIssues(ctx, client)
	volumes := collectVolumeIssues(ctx, client, time.Now())

	// Most recent first (RFC3339 sorts chronologically as strings).
	sortBySinceDesc(pending)
	sortBySinceDesc(failed)
	sortBySinceDesc(nodesNotReady)
	sortBySinceDesc(volumes)

	writeJSON(w, http.StatusOK, map[string]any{
		"pending":       pending,
		"failed":        failed,
		"nodesNotReady": nodesNotReady,
		"volumes":       volumes,
	})
}

// collectPodIssues scans every pod once, splitting Pending/Failed ones
// (skipping terminating pods) into their respective issue lists.
func collectPodIssues(ctx context.Context, client kubernetes.Interface) (pending, failed []issueItem) {
	pending, failed = []issueItem{}, []issueItem{}
	pods, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return pending, failed
	}
	var jobs *jobOutcomes
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil {
			continue // terminating, not pending/failed
		}
		switch p.Status.Phase {
		case corev1.PodPending:
			reason, msg := pendingDetail(p)
			pending = append(pending, issueItem{
				Kind: "pod", Namespace: p.Namespace, Name: p.Name,
				Since: rfc3339(p.CreationTimestamp.Time), Reason: reason, Message: msg,
				Containers: containerNames(p),
			})
		case corev1.PodFailed:
			reason, msg, since := failedDetail(p)
			if jobs == nil {
				jobs = loadJobOutcomes(ctx, client)
			}
			if jobs.superseded(p, since) {
				continue
			}
			failed = append(failed, issueItem{
				Kind: "pod", Namespace: p.Namespace, Name: p.Name,
				Since: rfc3339(since), Reason: reason, Message: msg,
				Containers: containerNames(p),
			})
		case corev1.PodRunning:
			// A crash-looping container (by far the most common real-world
			// failure) never changes the pod's Phase away from Running —
			// that only reflects whether the pod was *ever* successfully
			// started, not whether it's healthy now. Surface it here too,
			// or it silently never appears as an issue at all.
			if reason, msg, ok := runningContainerIssue(p); ok {
				failed = append(failed, issueItem{
					Kind: "pod", Namespace: p.Namespace, Name: p.Name,
					Since: rfc3339(unreadySince(p)), Reason: reason, Message: msg,
					Containers: containerNames(p),
				})
			}
		}
	}
	return pending, failed
}

// jobOutcomes answers whether a failed Job pod still matters. Keyed
// "namespace/name"; built lazily, only when a failed pod turns up.
type jobOutcomes struct {
	complete    map[string]bool      // Job → reached Complete (a retry passed)
	cronOf      map[string]string    // Job → owning CronJob
	cronSuccess map[string]time.Time // CronJob → status.lastSuccessfulTime
}

func loadJobOutcomes(ctx context.Context, client kubernetes.Interface) *jobOutcomes {
	o := &jobOutcomes{complete: map[string]bool{}, cronOf: map[string]string{}, cronSuccess: map[string]time.Time{}}
	if list, err := client.BatchV1().Jobs("").List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			j := &list.Items[i]
			key := j.Namespace + "/" + j.Name
			o.complete[key] = jobComplete(j)
			for _, ref := range j.OwnerReferences {
				if ref.Kind == "CronJob" {
					o.cronOf[key] = ref.Name
				}
			}
		}
	}
	if list, err := client.BatchV1().CronJobs("").List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			c := &list.Items[i]
			if c.Status.LastSuccessfulTime != nil {
				o.cronSuccess[c.Namespace+"/"+c.Name] = c.Status.LastSuccessfulTime.Time
			}
		}
	}
	return o
}

// superseded reports a failed pod whose Job went on to complete (a later
// retry passed), or whose CronJob has succeeded since it failed — the run it
// belonged to is history, not an open issue. Unknown Jobs (deleted, or not
// listable under this RBAC) are kept.
func (o *jobOutcomes) superseded(p *corev1.Pod, failedAt time.Time) bool {
	for _, ref := range p.OwnerReferences {
		if ref.Kind != "Job" {
			continue
		}
		key := p.Namespace + "/" + ref.Name
		if o.complete[key] {
			return true
		}
		if cron, ok := o.cronOf[key]; ok {
			if t, ok := o.cronSuccess[p.Namespace+"/"+cron]; ok && t.After(failedAt) {
				return true
			}
		}
	}
	return false
}

func jobComplete(j *batchv1.Job) bool {
	for _, c := range j.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// collectNodeIssues returns one issueItem per node whose Ready condition isn't True.
func collectNodeIssues(ctx context.Context, client kubernetes.Interface) []issueItem {
	nodesNotReady := []issueItem{}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nodesNotReady
	}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		c, ok := notReadyCondition(n)
		if !ok {
			continue
		}
		reason := c.Reason
		if reason == "" {
			reason = "NotReady"
		}
		nodesNotReady = append(nodesNotReady, issueItem{
			Kind: "node", Name: n.Name,
			Since: rfc3339(c.LastTransitionTime.Time), Reason: reason, Message: c.Message,
		})
	}
	return nodesNotReady
}

// notReadyCondition returns the node's NodeReady condition, if it isn't True.
func notReadyCondition(n *corev1.Node) (corev1.NodeCondition, bool) {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue {
			return c, true
		}
	}
	return corev1.NodeCondition{}, false
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func sortBySinceDesc(items []issueItem) {
	sort.Slice(items, func(i, j int) bool { return items[i].Since > items[j].Since })
}

func containerNames(p *corev1.Pod) []string {
	names := make([]string, 0, len(p.Spec.Containers))
	for _, c := range p.Spec.Containers {
		names = append(names, c.Name)
	}
	return names
}

// pendingDetail derives why a pod is Pending from its status alone (no events):
// a container waiting reason, else Unschedulable, else the pod-level reason.
func pendingDetail(p *corev1.Pod) (reason, message string) {
	for _, cs := range p.Status.InitContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return w.Reason, w.Message
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return w.Reason, w.Message
		}
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status != corev1.ConditionTrue {
			return "Unschedulable", c.Message
		}
	}
	if p.Status.Reason != "" {
		return p.Status.Reason, p.Status.Message
	}
	return "Pending", p.Status.Message
}

// failedDetail derives the failure reason/detail and the time it failed.
func failedDetail(p *corev1.Pod) (reason, message string, since time.Time) {
	reason, message = p.Status.Reason, p.Status.Message
	if reason == "" {
		reason, message = firstTerminationReason(p, message)
	}
	if reason == "" {
		reason = "Failed"
	}
	if message == "" {
		message = exitCodes(p)
	}
	since = latestTerminationTime(p)
	if since.IsZero() {
		since = p.CreationTimestamp.Time
	}
	return reason, message, since
}

// exitCodes names each container that exited non-zero — the one detail a
// bare "Error" reason leaves out, and the first thing to check before logs.
func exitCodes(p *corev1.Pod) string {
	var parts []string
	for _, list := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for _, cs := range list {
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				parts = append(parts, fmt.Sprintf("container %s exited with code %d", cs.Name, t.ExitCode))
			}
		}
	}
	return strings.Join(parts, "; ")
}

// firstTerminationReason returns the reason of the first container found in a
// terminated state with a non-empty reason, falling back to message when it
// was still empty (a pod-level message from the caller wins otherwise).
func firstTerminationReason(p *corev1.Pod, message string) (reason, msg string) {
	for _, cs := range p.Status.ContainerStatuses {
		t := cs.State.Terminated
		if t == nil || t.Reason == "" {
			continue
		}
		if message == "" {
			message = t.Message
		}
		return t.Reason, message
	}
	return "", message
}

// runningContainerIssue reports the first not-ready container's waiting
// reason for a Running pod — e.g. CrashLoopBackOff, ImagePullBackOff — which
// a healthy Running pod never has (all its containers are Ready).
func runningContainerIssue(p *corev1.Pod) (reason, message string, ok bool) {
	for _, cs := range p.Status.ContainerStatuses {
		if !cs.Ready && cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			return cs.State.Waiting.Reason, cs.State.Waiting.Message, true
		}
	}
	return "", "", false
}

// unreadySince returns when the pod's Ready condition last turned False,
// falling back to its creation time when that condition isn't present.
func unreadySince(p *corev1.Pod) time.Time {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status != corev1.ConditionTrue {
			return c.LastTransitionTime.Time
		}
	}
	return p.CreationTimestamp.Time
}

// latestTerminationTime returns the FinishedAt of whichever container
// terminated most recently (the zero time if none did).
func latestTerminationTime(p *corev1.Pod) time.Time {
	var since time.Time
	for _, cs := range p.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.FinishedAt.After(since) {
			since = t.FinishedAt.Time
		}
	}
	return since
}

// podLogTail is the end of a failed pod's crashed container's log, attached
// to get_issues' failed items when the MCP caller asks for withLogs.
type podLogTail struct {
	Container string   `json:"container"`
	Previous  bool     `json:"previous,omitempty"` // read from the instance before the current restart
	Lines     []string `json:"lines,omitempty"`
	Error     string   `json:"error,omitempty"`
}

const (
	issueLogPods    = 10
	issueLogLines   = 3
	issueLogTimeout = 3 * time.Second
)

// attachFailedPodLogs fills LastLogs on the first issueLogPods pods of
// failed, reading at most issueLogLines lines each under issueLogTimeout —
// a slow or gone pod costs a few seconds, never the whole answer. The issues
// feed itself never does this: the overview polls it, and one log read per
// failed pod there would be a request storm.
func (s *Server) attachFailedPodLogs(ctx context.Context, contextName string, failed []issueItemShape) {
	client, err := s.mgr.ClientFor(contextName)
	if err != nil {
		return
	}
	n := 0
	for i := range failed {
		it := &failed[i]
		if it.Kind != "pod" || n == issueLogPods {
			continue
		}
		n++
		it.LastLogs = readCrashTail(ctx, client, it.Namespace, it.Name)
	}
}

func readCrashTail(ctx context.Context, client kubernetes.Interface, namespace, name string) *podLogTail {
	ctx, cancel := context.WithTimeout(ctx, issueLogTimeout)
	defer cancel()
	pod, err := client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return &podLogTail{Error: err.Error()}
	}
	container, previous, ok := crashedContainer(pod)
	if !ok {
		return nil // nothing exited non-zero (e.g. evicted): no log to point at
	}
	tail := int64(issueLogLines)
	out := &podLogTail{Container: container, Previous: previous}
	text, err := readContainerLogs(ctx, client, namespace, logTarget{pod: name, container: container},
		&corev1.PodLogOptions{TailLines: &tail, Previous: previous})
	if err != nil {
		out.Error = err.Error()
		return out
	}
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if l != "" {
			out.Lines = append(out.Lines, l)
		}
	}
	return out
}

// crashedContainer picks the container whose log explains the failure: one
// that terminated non-zero and is still terminated (a failed Job pod), else
// one whose last instance did (a crash loop: read --previous). Init
// containers come first, since a failed init step stops everything after it.
func crashedContainer(p *corev1.Pod) (name string, previous, ok bool) {
	statuses := append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...)
	for _, cs := range statuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return cs.Name, false, true
		}
	}
	for _, cs := range statuses {
		if t := cs.LastTerminationState.Terminated; t != nil && t.ExitCode != 0 {
			return cs.Name, true, true
		}
	}
	return "", false, false
}

// releasedPVGrace is how long a Released PV may sit before it's an issue:
// long enough for a migration or a manual rebind, short enough that a
// leftover from months ago doesn't go unnoticed.
const releasedPVGrace = 7 * 24 * time.Hour

// collectVolumeIssues flags the PersistentVolumes nobody is going to clean
// up on their own: Failed ones, Released ones past releasedPVGrace (or of
// unknown age, on a cluster without status.lastPhaseTransitionTime), and any
// whose CSI driver is gone from the cluster — those can never be mounted or
// reclaimed again. The driver check only runs when both CSIDrivers and
// CSINodes could be listed, so missing RBAC never reads as a missing driver.
func collectVolumeIssues(ctx context.Context, client kubernetes.Interface, now time.Time) []issueItem {
	out := []issueItem{}
	pvs, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return out
	}
	drivers := installedCSIDrivers(ctx, client)
	for i := range pvs.Items {
		if it, ok := volumeIssue(&pvs.Items[i], drivers, now); ok {
			out = append(out, it)
		}
	}
	return out
}

func volumeIssue(pv *corev1.PersistentVolume, drivers map[string]bool, now time.Time) (issueItem, bool) {
	if pv.DeletionTimestamp != nil {
		return issueItem{}, false
	}
	since := pv.CreationTimestamp.Time
	if t := pv.Status.LastPhaseTransitionTime; t != nil {
		since = t.Time
	}
	detail := []string{}
	if b := kube.PVBackend(pv); b != "" {
		detail = append(detail, b)
	}
	if pv.Spec.ClaimRef != nil {
		detail = append(detail, "was "+pv.Spec.ClaimRef.Namespace+"/"+pv.Spec.ClaimRef.Name)
	}
	item := issueItem{Kind: "pv", Name: pv.Name, Since: rfc3339(since)}
	reason := ""
	if csi := pv.Spec.CSI; csi != nil && drivers != nil && !drivers[csi.Driver] {
		reason = "CSIDriverMissing"
		detail = append([]string{fmt.Sprintf("CSI driver %s is not installed, so this volume can't be mounted or reclaimed", csi.Driver)}, detail...)
	}
	switch pv.Status.Phase {
	case corev1.VolumeFailed:
		if reason == "" {
			reason = "VolumeFailed"
		}
		if pv.Status.Message != "" {
			detail = append([]string{pv.Status.Message}, detail...)
		}
	case corev1.VolumeReleased:
		known := pv.Status.LastPhaseTransitionTime != nil
		if reason == "" && known && now.Sub(since) < releasedPVGrace {
			return issueItem{}, false
		}
		if reason == "" {
			reason = "Released"
		}
		when := "for an unknown time"
		if known {
			when = "for " + compactAge(now.Sub(since))
		}
		detail = append(detail, fmt.Sprintf("released %s, reclaim %s", when, pv.Spec.PersistentVolumeReclaimPolicy))
	}
	if reason == "" {
		return issueItem{}, false
	}
	item.Reason, item.Message = reason, strings.Join(detail, "; ")
	return item, true
}

// installedCSIDrivers is every driver registered as a CSIDriver object or on
// any node's CSINode — or nil when either list fails (no RBAC, old API).
func installedCSIDrivers(ctx context.Context, client kubernetes.Interface) map[string]bool {
	objs, err := client.StorageV1().CSIDrivers().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	nodes, err := client.StorageV1().CSINodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, d := range objs.Items {
		out[d.Name] = true
	}
	for _, n := range nodes.Items {
		for _, d := range n.Spec.Drivers {
			out[d.Name] = true
		}
	}
	return out
}
