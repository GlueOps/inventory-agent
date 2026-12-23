package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	payload "github.com/glueops/inventory-agent/internal/schema"
)

func node(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"node.kubernetes.io/instance-type": "m5.large"}},
		Spec:       corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-0123456789abcdef0"},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
			KubeletVersion:          "v1.35.8+k3s1",
			OSImage:                 "K3s v1.35.8+k3s1",
			OperatingSystem:         "linux",
			Architecture:            "amd64",
			KernelVersion:           "6.12.107+deb13-amd64",
			ContainerRuntimeVersion: "containerd://2.2.7-k3s1",
			KubeProxyVersion:        "v1.35.8+k3s1",
			MachineID:               "machine-id-should-not-leak",
			BootID:                  "boot-id-should-not-leak",
		}},
	}
}

func clusterClient(objs ...runtime.Object) *fake.Clientset {
	client := fake.NewClientset(objs...)
	client.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{
		Major: "1", Minor: "35", GitVersion: "v1.35.8+k3s1", Platform: "linux/amd64",
	}
	return client
}

func TestClusterCollectsVersionAndNodes(t *testing.T) {
	client := clusterClient(node("k3d-captain-server-0"), node("k3d-captain-agent-1"), node("k3d-captain-agent-0"))
	log, _ := testLogger()
	section := Cluster(context.Background(), client, log)
	if section.Status != payload.StatusOK || section.Data == nil {
		t.Fatalf("unexpected: %+v", section)
	}
	d := section.Data
	if d.K8sVersion != "v1.35.8+k3s1" || d.K8sMajor != "1" || d.K8sMinor != "35" || d.Platform != "linux/amd64" {
		t.Fatalf("unexpected version: %+v", d)
	}
	if len(d.Nodes) != 3 || d.Nodes[0].NodeName != "k3d-captain-agent-0" || d.Nodes[2].NodeName != "k3d-captain-server-0" {
		t.Fatalf("nodes not sorted/complete: %+v", d.Nodes)
	}
	raw, _ := json.Marshal(section)
	for _, forbidden := range []string{"should-not-leak", "providerID", "aws:///", "m5.large", "kubeProxyVersion", "kube_proxy"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("cluster payload leaks %q", forbidden)
		}
	}
}

func gluekubeCM(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "gluekube-versions", Namespace: "default"},
		Data:       data,
	}
}

func TestClusterGluekubeMetadataPresent(t *testing.T) {
	client := clusterClient(node("n1"), gluekubeCM(map[string]string{
		"gluekube_version":            "v1.35.9-gluekube.5",
		"control_plane_node_versions": `["v1.35.9"]`,
		"worker_node_versions":        `["v1.34.12", "v1.35.9"]`,
		"unrelated":                   "should-not-leak",
	}))
	log, _ := testLogger()
	section := Cluster(context.Background(), client, log)
	gk := section.Data.Gluekube
	if section.Status != payload.StatusOK || gk == nil {
		t.Fatalf("unexpected: %+v", section)
	}
	raw, _ := json.Marshal(gk)
	want := `{"gluekube_version":"v1.35.9-gluekube.5","control_plane_node_versions":["v1.35.9"],"worker_node_versions":["v1.34.12","v1.35.9"]}`
	if string(raw) != want {
		t.Fatalf("got %s, want %s", raw, want)
	}
	all, _ := json.Marshal(section)
	if strings.Contains(string(all), "should-not-leak") {
		t.Error("unknown ConfigMap keys leaked into the payload")
	}
}

func TestClusterGluekubeMetadataAbsentIsOmitted(t *testing.T) {
	log, logs := testLogger()
	section := Cluster(context.Background(), clusterClient(node("n1")), log)
	if section.Status != payload.StatusOK || section.Data.Gluekube != nil {
		t.Fatalf("expected ok without gluekube, got %+v", section)
	}
	if strings.Contains(logs.String(), "gluekube") {
		t.Errorf("an absent ConfigMap must not be logged: %s", logs)
	}
	raw, _ := json.Marshal(section)
	if strings.Contains(string(raw), "gluekube") {
		t.Errorf("gluekube key must be omitted when the ConfigMap is absent: %s", raw)
	}
}

func TestClusterGluekubeMetadataPartialOmitsMissingKeys(t *testing.T) {
	client := clusterClient(node("n1"), gluekubeCM(map[string]string{
		"gluekube_version":     " v1.35.9-gluekube.5 ",
		"worker_node_versions": `[" ", "v1.35.9 "]`,
	}))
	log, _ := testLogger()
	section := Cluster(context.Background(), client, log)
	raw, _ := json.Marshal(section.Data.Gluekube)
	if string(raw) != `{"gluekube_version":"v1.35.9-gluekube.5","worker_node_versions":["v1.35.9"]}` {
		t.Fatalf("unexpected partial payload: %s", raw)
	}
}

func TestClusterGluekubeMetadataMalformedListsAreOmitted(t *testing.T) {
	for name, val := range map[string]string{
		"not json":     "v1.35.9",
		"old csv form": "v1.34.12,v1.35.9",
		"not an array": `{"a":"b"}`,
		"non-string":   `[1, 2]`,
		"empty array":  `[]`,
		"only blanks":  `["", " "]`,
		"blank":        "  ",
	} {
		t.Run(name, func(t *testing.T) {
			client := clusterClient(node("n1"), gluekubeCM(map[string]string{
				"gluekube_version":     "v1.35.9-gluekube.5",
				"worker_node_versions": val,
			}))
			log, _ := testLogger()
			section := Cluster(context.Background(), client, log)
			raw, _ := json.Marshal(section.Data.Gluekube)
			if section.Status != payload.StatusOK || string(raw) != `{"gluekube_version":"v1.35.9-gluekube.5"}` {
				t.Fatalf("expected list omitted, got %s", raw)
			}
		})
	}
}

func TestClusterGluekubeMetadataEmptyConfigMapIsOmitted(t *testing.T) {
	log, _ := testLogger()
	section := Cluster(context.Background(), clusterClient(node("n1"), gluekubeCM(nil)), log)
	if section.Data.Gluekube != nil {
		t.Fatalf("expected nil, got %+v", section.Data.Gluekube)
	}
}

func TestClusterGluekubeMetadataErrorsDoNotFailSection(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantReason string
	}{
		"forbidden":   {apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "gluekube-versions", errors.New("denied")), "rbac_denied"},
		"unavailable": {apierrors.NewServiceUnavailable("down"), "api_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			client := clusterClient(node("n1"))
			client.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			log, logs := testLogger()
			section := Cluster(context.Background(), client, log)
			if section.Status != payload.StatusOK || section.Data == nil || section.Data.Gluekube != nil || len(section.Data.Nodes) != 1 {
				t.Fatalf("section must stay ok without gluekube, got %+v", section)
			}
			if !strings.Contains(logs.String(), "gluekube metadata unavailable") || !strings.Contains(logs.String(), tc.wantReason) {
				t.Errorf("expected a warning with reason %q, got: %s", tc.wantReason, logs)
			}
		})
	}
}

func TestClusterGluekubeMetadataBounds(t *testing.T) {
	atLimit := strings.Repeat("a", maxVersionLen)
	overLimit := strings.Repeat("b", maxVersionLen+1)
	var many []string
	for i := 0; i < maxVersionEntries+5; i++ {
		many = append(many, fmt.Sprintf("v1.%d.0", i))
	}
	manyJSON, _ := json.Marshal(many)
	client := clusterClient(node("n1"), gluekubeCM(map[string]string{
		"gluekube_version":            overLimit,
		"control_plane_node_versions": `["v1.35.9", "` + atLimit + `", "` + overLimit + `"]`,
		"worker_node_versions":        string(manyJSON),
	}))
	log, logs := testLogger()
	gk := Cluster(context.Background(), client, log).Data.Gluekube
	if gk == nil {
		t.Fatal("expected gluekube object")
	}
	if gk.GluekubeVersion != "" {
		t.Errorf("over-long gluekube_version must be dropped, got %d characters", len(gk.GluekubeVersion))
	}
	if got := strings.Join(gk.ControlPlaneNodeVersions, ","); got != "v1.35.9,"+atLimit {
		t.Errorf("a value of exactly %d characters must be kept and a longer one dropped, got %d entries", maxVersionLen, len(gk.ControlPlaneNodeVersions))
	}
	if len(gk.WorkerNodeVersions) != maxVersionEntries || gk.WorkerNodeVersions[0] != "v1.0.0" {
		t.Errorf("list must keep the first %d entries, got %d", maxVersionEntries, len(gk.WorkerNodeVersions))
	}
	// One warning per key and reason, naming the key, never the value.
	out := logs.String()
	for _, want := range []string{
		`"key":"gluekube_version","reason":"invalid_value"`,
		`"key":"control_plane_node_versions","reason":"invalid_value"`,
		`"key":"worker_node_versions","reason":"truncated"`,
	} {
		if strings.Count(out, want) != 1 {
			t.Errorf("expected exactly one log line with %s, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, overLimit) || strings.Contains(out, "v1.40.0") {
		t.Error("logs must not contain the dropped values")
	}
}

func TestClusterGluekubeVersionAcceptsBranchBuildNames(t *testing.T) {
	// GlueKube's container_image workflow sets GLUEKUBE_VERSION to github.ref_name:
	// the release tag, or the branch name on a manual run from a branch.
	for _, v := range []string{"v1.35.9-gluekube.5", "dev", "feat/record-versions", "feat/a@b#c"} {
		client := clusterClient(node("n1"), gluekubeCM(map[string]string{"gluekube_version": v}))
		log, _ := testLogger()
		gk := Cluster(context.Background(), client, log).Data.Gluekube
		if gk == nil || gk.GluekubeVersion != v {
			t.Errorf("gluekube_version %q must be kept, got %+v", v, gk)
		}
	}
}

func TestClusterNodesForbidden(t *testing.T) {
	client := clusterClient()
	client.PrependReactor("list", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("denied"))
	})
	log, _ := testLogger()
	section := Cluster(context.Background(), client, log)
	if section.Status != payload.StatusError || section.Error != payload.ErrRBACDenied || section.Data != nil {
		t.Fatalf("expected rbac_denied, got %+v", section)
	}
}

func TestClusterNilClientIsAPIUnavailable(t *testing.T) {
	log, _ := testLogger()
	section := Cluster(context.Background(), nil, log)
	if section.Status != payload.StatusError || section.Error != payload.ErrAPIUnavailable {
		t.Fatalf("expected api_unavailable, got %+v", section)
	}
}

func TestClusterUID(t *testing.T) {
	client := clusterClient(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID("7897eb25-7a75-4903-b0f2-b8a849977428")}})
	uid, err := ClusterUID(context.Background(), client)
	if err != nil || uid != "7897eb25-7a75-4903-b0f2-b8a849977428" {
		t.Fatalf("got %q, %v", uid, err)
	}
	if _, err := ClusterUID(context.Background(), clusterClient()); !apierrors.IsNotFound(err) {
		t.Fatalf("expected not found, got %v", err)
	}
}

func TestClassify(t *testing.T) {
	gr := schema.GroupResource{Resource: "pods"}
	cases := []struct {
		err  error
		want string
	}{
		{apierrors.NewForbidden(gr, "x", errors.New("no")), payload.ErrRBACDenied},
		{apierrors.NewUnauthorized("no"), payload.ErrRBACDenied},
		{apierrors.NewServiceUnavailable("down"), payload.ErrAPIUnavailable},
		{apierrors.NewInternalError(errors.New("boom")), payload.ErrAPIUnavailable},
		{apierrors.NewTimeoutError("slow", 1), payload.ErrAPIUnavailable},
		{apierrors.NewServerTimeout(gr, "list", 1), payload.ErrAPIUnavailable},
		{apierrors.NewTooManyRequests("slow down", 1), payload.ErrAPIUnavailable},
		{apierrors.NewGenericServerResponse(502, "list", gr, "", "bad gateway", 0, true), payload.ErrAPIUnavailable},
		{&url.Error{Op: "Get", URL: "https://10.0.0.1", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, payload.ErrAPIUnavailable},
		{context.DeadlineExceeded, payload.ErrAPIUnavailable},
		{errNoClient, payload.ErrAPIUnavailable},
		{&DecodeError{Secret: "s", Stage: "gzip", Err: errors.New("x")}, payload.ErrDecodeFailed},
		{apierrors.NewNotFound(gr, "x"), payload.ErrInternal},
		{apierrors.NewBadRequest("bad"), payload.ErrInternal},
		{errors.New("something else"), payload.ErrInternal},
	}
	for _, c := range cases {
		if got := Classify(c.err); got != c.want {
			t.Errorf("Classify(%v) = %s, want %s", c.err, got, c.want)
		}
	}
}

func TestFormatTime(t *testing.T) {
	if got := FormatTime(parseHelmTime("2026-09-29T17:53:59.278912345+02:00")); got != "2026-09-29T15:53:59.278Z" {
		t.Fatalf("got %s", got)
	}
	if got := FormatTime(parseHelmTime("2026-09-29T15:53:59Z")); got != "2026-09-29T15:53:59.000Z" {
		t.Fatalf("got %s", got)
	}
	if formatTimePtr(parseHelmTime("garbage")) != nil {
		t.Fatal("expected nil for unparseable time")
	}
}
