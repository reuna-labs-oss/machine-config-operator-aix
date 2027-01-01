//go:build aix

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	opv1 "github.com/openshift/api/operator/v1"
	ctrlcommon "github.com/openshift/machine-config-operator/pkg/controller/common"
	"github.com/openshift/machine-config-operator/pkg/daemon/constants"
	"github.com/openshift/machine-config-operator/test/helpers"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// firstBootWriter writes to the fake API server and answers cordon and uncordon
// requests at once, as the drain controller would.
type firstBootWriter struct {
	client kubernetes.Interface
	name   string
	events []string
}

func (w *firstBootWriter) Run(<-chan struct{}) {}

func (w *firstBootWriter) SetAnnotations(annos map[string]string) (*corev1.Node, error) {
	node, err := w.client.CoreV1().Nodes().Get(context.TODO(), w.name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	for k, v := range annos {
		node.Annotations[k] = v
	}
	return w.client.CoreV1().Nodes().Update(context.TODO(), node, metav1.UpdateOptions{})
}

func (w *firstBootWriter) setState(state string) error {
	_, err := w.SetAnnotations(map[string]string{constants.MachineConfigDaemonStateAnnotationKey: state})
	return err
}

func (w *firstBootWriter) SetDone(*stateAndConfigs) error {
	return w.setState(constants.MachineConfigDaemonStateDone)
}
func (w *firstBootWriter) SetWorking() error {
	return w.setState(constants.MachineConfigDaemonStateWorking)
}
func (w *firstBootWriter) SetUnreconcilable(error) error {
	return w.setState(constants.MachineConfigDaemonStateUnreconcilable)
}
func (w *firstBootWriter) SetDegraded(error) error {
	return w.setState(constants.MachineConfigDaemonStateDegraded)
}

func (w *firstBootWriter) SetDesiredDrainer(value string) error {
	_, err := w.SetAnnotations(map[string]string{
		constants.DesiredDrainerAnnotationKey:     value,
		constants.LastAppliedDrainerAnnotationKey: value,
	})
	return err
}

func (w *firstBootWriter) Eventf(_, reason, _ string, _ ...interface{}) {
	w.events = append(w.events, reason)
}

func TestPasswordHash(t *testing.T) {
	// The only account that is surely there; its hash is not printed.
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	hash, err := getUserPasswordHash("daemon")
	require.NoError(t, err)
	require.Equal(t, "*", hash)
}

// TestFirstBoot takes a new node from the annotations file of install-mcd.sh to
// state Done, with the reboot in between left out.
func TestFirstBoot(t *testing.T) {
	const nodeName = "node_name_test"
	confDir := filepath.Dir(constants.InitialNodeAnnotationsFilePath)
	if _, err := os.Stat(confDir); os.Getuid() != 0 || !os.IsNotExist(err) {
		t.Skipf("needs root and a host without %s", confDir)
	}
	require.NoError(t, os.MkdirAll(confDir, 0o755))
	t.Cleanup(func() { os.RemoveAll(confDir) })
	_, err := os.Stat(filepath.Dir(internalRegistryAuthFile))
	if os.IsNotExist(err) {
		t.Cleanup(func() { os.RemoveAll(filepath.Dir(internalRegistryAuthFile)) })
	}

	target := filepath.Join(t.TempDir(), "sub", "file")
	mc := helpers.NewMachineConfig("rendered-aix-1", nil, "quay.io/rhcos@sha256:1", nil)
	ign := ctrlcommon.NewIgnConfig()
	ign.Storage.Files = append(ign.Storage.Files, ctrlcommon.NewIgnFile(target, "hello\n"))
	mc.Spec.Config.Raw = helpers.MarshalOrDie(ign)

	f := newFixture(t)
	f.mcLister = append(f.mcLister, mc)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Annotations: map[string]string{"volumes.kubernetes.io/controller-managed-attach-detach": "true"}}}
	f.nodeLister = append(f.nodeLister, node)
	cc := &mcfgv1.ControllerConfig{ObjectMeta: metav1.ObjectMeta{Name: ctrlcommon.ControllerConfigName}}
	cc.Spec.InternalRegistryPullSecret = []byte("{}")
	f.objects = append(f.objects, cc)
	f.oObjects = append(f.oObjects, &opv1.MachineConfiguration{ObjectMeta: metav1.ObjectMeta{Name: ctrlcommon.MCOOperatorKnobsObjectName}})
	d := f.newController()
	_, err = f.kubeclient.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	d.skipReboot = true // never reboot the test host
	d.exitCh = make(chan error, 10)
	d.node = node
	d.fgHandler = ctrlcommon.NewFeatureGatesHardcodedHandler(nil, nil)
	writer := &firstBootWriter{client: f.kubeclient, name: nodeName}
	d.nodeWriter = writer
	annotation := func(key string) string {
		node, err := f.kubeclient.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
		require.NoError(t, err)
		return node.Annotations[key]
	}

	require.ErrorContains(t, d.checkStateOnFirstRun(), "-c RENDERED_CONFIG")

	write := func(name string) {
		require.NoError(t, os.WriteFile(constants.InitialNodeAnnotationsFilePath, []byte(`{"machineconfiguration.openshift.io/currentConfig":"`+name+
			`","machineconfiguration.openshift.io/desiredConfig":"`+name+`","machineconfiguration.openshift.io/state":"Working"}`), 0o644))
	}
	write("rendered-aix-typo")
	require.ErrorContains(t, d.checkStateOnFirstRun(), "rendered-aix-typo")
	require.Empty(t, annotation(constants.CurrentMachineConfigAnnotationKey), "a wrong name must not stick to the node")

	write(mc.Name)
	require.NoError(t, d.checkStateOnFirstRun())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "hello\n", string(got))
	require.Equal(t, constants.MachineConfigDaemonStateWorking, annotation(constants.MachineConfigDaemonStateAnnotationKey), "it waits for the reboot")
	require.NoFileExists(t, constants.InitialNodeAnnotationsFilePath)
	require.Contains(t, writer.events, "OSUpdateIgnored")

	// The next start of the daemon, after the reboot.
	require.NoError(t, d.checkStateOnFirstRun())
	require.Equal(t, constants.MachineConfigDaemonStateDone, annotation(constants.MachineConfigDaemonStateAnnotationKey))

	require.NoError(t, os.WriteFile(target, []byte("changed\n"), 0o644))
	require.Error(t, d.checkStateOnFirstRun(), "drift is an error, not a reason to apply the config again")
}
