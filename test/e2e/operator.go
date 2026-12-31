package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	o "github.com/onsi/gomega"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"

	"github.com/openshift/cluster-kube-descheduler-operator/pkg/softtainter"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextclientv1 "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/util/taints"
	"k8s.io/utils/clock"
	utilpointer "k8s.io/utils/pointer"

	descv1 "github.com/openshift/cluster-kube-descheduler-operator/pkg/apis/descheduler/v1"
	deschclient "github.com/openshift/cluster-kube-descheduler-operator/pkg/generated/clientset/versioned"
	ssscheme "github.com/openshift/cluster-kube-descheduler-operator/pkg/generated/clientset/versioned/scheme"
	"github.com/openshift/cluster-kube-descheduler-operator/pkg/operator/operatorclient"
	"github.com/openshift/cluster-kube-descheduler-operator/test/e2e/bindata"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
)

const (
	baseConf                                           = "base"
	kubeVirtRelieveAndMigrateConf                      = "devKubeVirtRelieveAndMigrate"
	kubeVirtLabelKey                                   = "kubevirt.io/schedulable"
	kubeVirtLabelValue                                 = "true"
	workersLabelSelector                               = "node-role.kubernetes.io/worker="
	EXPERIMENTAL_DISABLE_PSI_CHECK                     = "EXPERIMENTAL_DISABLE_PSI_CHECK"
	deschedulerOperandServiceAccountName               = "openshift-descheduler-operand"
	deschedulerOperandClusterRoleName                  = "openshift-descheduler-operand"
	deschedulerOperandClusterRoleBindingName           = "openshift-descheduler-operand"
	deschedulerOperandRoleName                         = "openshift-descheduler-operand"
	deschedulerOperandRoleBindingName                  = "openshift-descheduler-operand"
	softTainterDeploymentName                          = "softtainter"
	softTainterServiceAccountName                      = "openshift-descheduler-softtainter"
	softTainterClusterRoleName                         = "openshift-descheduler-softtainter"
	softTainterClusterRoleBindingName                  = "openshift-descheduler-softtainter"
	softTainterRoleName                                = "openshift-descheduler-softtainter"
	softTainterRoleBindingName                         = "openshift-descheduler-softtainter"
	softTainterClusterMonitoringViewClusterRoleBinding = "openshift-descheduler-softtainter-monitoring"
	softTainterValidatingAdmissionPolicyName           = "openshift-descheduler-softtainter-vap"
	softTainterValidatingAdmissionPolicyBindingName    = "openshift-descheduler-softtainter-vap-binding"
)

var operatorConfigsAppliers = map[string]func(context.Context, *deschclient.Clientset) error{
	baseConf:                      operatorConfigsApplier("assets/07_descheduler-operator.cr.yaml"),
	kubeVirtRelieveAndMigrateConf: operatorConfigsApplier("assets/07_descheduler-operator.cr.devKubeVirtRelieveAndMigrate.yaml"),
}

func operatorConfigsApplier(path string) func(context.Context, *deschclient.Clientset) error {
	return func(ctx context.Context, deschClient *deschclient.Clientset) error {
		requiredObj, err := runtime.Decode(ssscheme.Codecs.UniversalDecoder(descv1.SchemeGroupVersion), bindata.MustAsset(path))
		if err != nil {
			klog.Errorf("Unable to decode %v: %v", path, err)
			return err
		}
		requiredDesch := requiredObj.(*descv1.KubeDescheduler)
		existingDesch, err := deschClient.KubedeschedulersV1().KubeDeschedulers(requiredDesch.Namespace).Get(ctx, requiredDesch.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				_, err = deschClient.KubedeschedulersV1().KubeDeschedulers(requiredDesch.Namespace).Create(ctx, requiredDesch, metav1.CreateOptions{})
				return err
			} else {
				return err
			}
		}
		// Preserve spec.observedConfig: the config observer owns it and writes
		// it back after every wipe, which bumps the generation and rolls the
		// operand for no reason.
		requiredDesch.Spec.ObservedConfig = existingDesch.Spec.ObservedConfig
		// Skip the update when the spec already matches: an unconditional
		// update bumps the CR generation and rolls the operand Deployment even
		// when nothing changed, feeding the pathological-event monitor in
		// serial-ote.
		if apiequality.Semantic.DeepEqual(existingDesch.Spec, requiredDesch.Spec) {
			return nil
		}
		requiredDesch.Spec.DeepCopyInto(&existingDesch.Spec)
		existingDesch.ObjectMeta.Annotations = requiredDesch.ObjectMeta.Annotations
		existingDesch.ObjectMeta.Labels = requiredDesch.ObjectMeta.Labels
		_, err = deschClient.KubedeschedulersV1().KubeDeschedulers(requiredDesch.Namespace).Update(ctx, existingDesch, metav1.UpdateOptions{})
		// retry once on conflicts
		if apierrors.IsConflict(err) {
			existingDesch, err = deschClient.KubedeschedulersV1().KubeDeschedulers(requiredDesch.Namespace).Get(ctx, requiredDesch.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			requiredDesch.Spec.ObservedConfig = existingDesch.Spec.ObservedConfig
			if apiequality.Semantic.DeepEqual(existingDesch.Spec, requiredDesch.Spec) {
				return nil
			}
			requiredDesch.Spec.DeepCopyInto(&existingDesch.Spec)
			existingDesch.ObjectMeta.Annotations = requiredDesch.ObjectMeta.Annotations
			existingDesch.ObjectMeta.Labels = requiredDesch.ObjectMeta.Labels
			_, err = deschClient.KubedeschedulersV1().KubeDeschedulers(requiredDesch.Namespace).Update(ctx, existingDesch, metav1.UpdateOptions{})
		}
		return err
	}
}

// setupOperator sets up the operator and waits for it to be ready.
// This function works with both standard Go testing and Ginkgo.
func setupOperator(
	ctx context.Context,
	kubeClient *k8sclient.Clientset,
	deschClient *deschclient.Clientset,
	apiExtClient *apiextclientv1.Clientset,
) error {
	eventRecorder := events.NewKubeRecorder(kubeClient.CoreV1().Events("default"), "test-e2e", &corev1.ObjectReference{}, clock.RealClock{})

	assets := []struct {
		path           string
		readerAndApply func(objBytes []byte) error
	}{
		{
			path: "assets/00_kube-descheduler-operator-crd.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyCustomResourceDefinitionV1(ctx, apiExtClient.ApiextensionsV1(), eventRecorder, resourceread.ReadCustomResourceDefinitionV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/01_namespace.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyNamespace(ctx, kubeClient.CoreV1(), eventRecorder, resourceread.ReadNamespaceV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/02_serviceaccount.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyServiceAccount(ctx, kubeClient.CoreV1(), eventRecorder, resourceread.ReadServiceAccountV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/03_clusterrole.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyClusterRole(ctx, kubeClient.RbacV1(), eventRecorder, resourceread.ReadClusterRoleV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/04_clusterrolebinding.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyClusterRoleBinding(ctx, kubeClient.RbacV1(), eventRecorder, resourceread.ReadClusterRoleBindingV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/04_prometheus-cluster-role-binding.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyClusterRoleBinding(ctx, kubeClient.RbacV1(), eventRecorder, resourceread.ReadClusterRoleBindingV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/03_role.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyRole(ctx, kubeClient.RbacV1(), eventRecorder, resourceread.ReadRoleV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/03_rolebinding.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyRoleBinding(ctx, kubeClient.RbacV1(), eventRecorder, resourceread.ReadRoleBindingV1OrDie(objBytes))
				return err
			},
		},
		{
			path: "assets/05_deployment.yaml",
			readerAndApply: func(objBytes []byte) error {
				required := resourceread.ReadDeploymentV1OrDie(objBytes)
				// override the operator image with the one built in the CI

				var operator_image, operand_image string

				if os.Getenv("OPERATOR_IMAGE") != "" {
					operator_image = os.Getenv("OPERATOR_IMAGE")
				} else {
					// E.g. RELEASE_IMAGE_LATEST=registry.build03.ci.openshift.org/ci-op-52fj47p4/stable:${component}
					registry := strings.Split(os.Getenv("RELEASE_IMAGE_LATEST"), "/")[0]
					operator_image = registry + "/" + os.Getenv("NAMESPACE") + "/" + "pipeline:cluster-kube-descheduler-operator"
				}

				if os.Getenv("OPERAND_IMAGE") != "" {
					operand_image = os.Getenv("OPERAND_IMAGE")
				} else {
					operand_image = "quay.io/jchaloup/descheduler:v5.3.2-0"
				}

				required.Spec.Template.Spec.Containers[0].Image = operator_image
				// OPERAND_IMAGE env
				for i, env := range required.Spec.Template.Spec.Containers[0].Env {
					if env.Name == "RELATED_IMAGE_OPERAND_IMAGE" {
						required.Spec.Template.Spec.Containers[0].Env[i].Value = operand_image
					} else if env.Name == "RELATED_IMAGE_SOFTTAINTER_IMAGE" {
						required.Spec.Template.Spec.Containers[0].Env[i].Value = operator_image
					}
				}
				_, _, err := resourceapply.ApplyDeployment(
					ctx,
					kubeClient.AppsV1(),
					eventRecorder,
					required,
					1000, // any random high number
				)
				return err
			},
		},
		{
			path: "assets/06_configmap.yaml",
			readerAndApply: func(objBytes []byte) error {
				_, _, err := resourceapply.ApplyConfigMap(ctx, kubeClient.CoreV1(), eventRecorder, resourceread.ReadConfigMapV1OrDie(objBytes))
				return err
			},
		},
	}

	// create required resources, e.g. namespace, crd, roles
	o.Eventually(func() bool {
		for _, asset := range assets {
			klog.Infof("Creating %v", asset.path)
			if err := asset.readerAndApply(bindata.MustAsset(asset.path)); err != nil {
				klog.Errorf("Unable to create %v: %v", asset.path, err)
				return false
			}
		}
		return true
	}).WithTimeout(10*time.Second).WithPolling(1*time.Second).Should(o.BeTrue(), "Unable to create Descheduler operator resources")

	// apply base CR for the operator
	err := operatorConfigsAppliers[baseConf](ctx, deschClient)
	if err != nil {
		klog.Errorf("Unable to apply a CR for Descheduler operator: %v", err)
		return fmt.Errorf("Unable to apply a CR for Descheduler operator: %v", err)
	}

	// wait for descheduler operator pod to be running
	deschOpPod, err := waitForPodRunningByNamePrefix(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName+"-operator", "", 2*time.Minute)
	if err != nil {
		klog.Errorf("Unable to wait for the Descheduler operator pod to run")
		return fmt.Errorf("Unable to wait for the Descheduler operator pod to run")
	}
	klog.Infof("Descheduler operator pod running in %v", deschOpPod.Name)

	// wait for descheduler pod to be running
	deschPod, err := waitForPodRunningByNamePrefix(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName, operatorclient.OperandName+"-operator", 2*time.Minute)
	if err != nil {
		klog.Errorf("Unable to wait for the Descheduler pod to run")
		return fmt.Errorf("Unable to wait for the Descheduler pod to run")
	}
	klog.Infof("Descheduler (operand) pod running in %v", deschPod.Name)

	// ensure that all the descheduler operand objects are there
	if err = checkDeschedulerOperandObjects(ctx, kubeClient, operatorclient.OperatorNamespace, true); err != nil {
		klog.Errorf("Missing expected descheduler operand object: %v", err)
		return fmt.Errorf("Missing expected descheduler operand object: %v", err)
	}
	klog.Infof("All the descheduler operand objects got properly created")

	return nil
}

// testSoftTainterController tests the soft tainter controller lifecycle.
// This function works with both standard Go testing and Ginkgo.
func testSoftTainterController(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	deschClient := GetDeschedulerClient()

	// The test drives the soft tainter through the KubeVirt profile; it only
	// needs some KubeDescheduler CR to exist beforehand.
	if err := ensureOperandRunning(ctx, kubeClient, deschClient); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	// ensure that softtainter additional objects are not there
	if err := checkSoftTainterObjects(ctx, kubeClient, operatorclient.OperatorNamespace, false); err != nil {
		t.Fatalf("Unexpected softTainter object: %v", err)
	}
	klog.Infof("No one of the softtainter additonal objects is there")

	cleanup := setupSoftTainterController(ctx, t, kubeClient, deschClient)
	defer cleanup()

	// wait for descheduler pod to be running
	deschPod, err := waitForPodRunningByNamePrefix(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName, operatorclient.OperandName+"-operator", 2*time.Minute)
	if err != nil {
		t.Fatalf("Unable to wait for the Descheduler pod to run")
	}
	klog.Infof("Descheduler pod running in %v", deschPod.Name)

	// ensure that all the softtainter additional objects are there
	if err = checkSoftTainterObjects(ctx, kubeClient, operatorclient.OperatorNamespace, true); err != nil {
		t.Fatalf("Missing expected softTainter object: %v", err)
	}
	klog.Infof("All the softtainter additonal objects got properly created")

	// apply test soft taints
	if err = applySoftTaints(ctx, kubeClient); err != nil {
		t.Fatalf("Failed applying softtaints: %v", err)
	}
	defer func(ctx context.Context, kubeClient *k8sclient.Clientset) {
		err := removeSoftTaints(ctx, kubeClient)
		if err != nil {
			t.Fatalf("Failed cleaning softtaints: %v", err)
		}
	}(ctx, kubeClient)

	// revert to base confing for the operator
	err = operatorConfigsAppliers[baseConf](ctx, deschClient)
	if err != nil {
		t.Fatalf("Unable to apply a CR for Descheduler operator: %v", err)
	}
	klog.Infof("Descheduler operator is now configured with base profile")

	// wait for softtainter pod to disappear
	err = waitForPodGoneByNamePrefix(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.SoftTainterOperandName, operatorclient.OperandName+"-operator")
	if err != nil {
		t.Fatalf("Unable to wait for the softtainter pod to disappear")
	}
	klog.Infof("softtainer pod disappeared")

	// ensure that all the softtainter additional objects are gone
	if err = checkSoftTainterObjects(ctx, kubeClient, operatorclient.OperatorNamespace, false); err != nil {
		t.Fatalf("Unexpected softTainter object: %v", err)
	}
	klog.Infof("No one of the softtainter additonal objects is there")

	// ensure that all the test soft taints got cleaned up
	softTaint := v1.Taint{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintValue, Effect: v1.TaintEffectPreferNoSchedule}
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: workersLabelSelector})
	if err != nil {
		t.Fatalf("Unexpected error fetching nodes: %v", err)
	}
	for _, node := range nodes.Items {
		if taints.TaintExists(node.Spec.Taints, &softTaint) {
			t.Fatalf("Unexpected leftover softtaint on node %v", node.Name)
		}
	}
	klog.Infof("All the test softtaints got properly cleaned up")
}

// testSoftTainterControllerWithVAP tests the soft tainter controller with Validating Admission Policy.
// This function works with both standard Go testing and Ginkgo.
func testSoftTainterControllerWithVAP(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	deschClient := GetDeschedulerClient()

	// The test drives the soft tainter through the KubeVirt profile; it only
	// needs some KubeDescheduler CR to exist beforehand.
	if err := ensureOperandRunning(ctx, kubeClient, deschClient); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	cleanup := setupSoftTainterController(ctx, t, kubeClient, deschClient)
	defer cleanup()

	saKubeconfig := os.Getenv("KUBECONFIG")
	saConfig, err := clientcmd.BuildConfigFromFlags("", saKubeconfig)
	if err != nil {
		t.Fatalf("Unable to build config: %v", err)
	}
	saConfig.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%v:%v", operatorclient.OperatorNamespace, softTainterServiceAccountName),
	}

	stClientset, err := k8sclient.NewForConfig(saConfig)
	if err != nil {
		t.Fatalf("Unable to build client: %v", err)
	}

	nodes, err := stClientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: workersLabelSelector})
	if err != nil {
		t.Fatalf("Unable to fetch nodes: %v", err)
	}
	if len(nodes.Items) < 1 {
		t.Fatalf("Unable to find a test node: %v", err)
	}
	tNode := &nodes.Items[0]

	defer func(ctx context.Context, kubeClient *k8sclient.Clientset) {
		err := removeSoftTaints(ctx, kubeClient)
		if err != nil {
			t.Fatalf("Failed cleaning softtaints: %v", err)
		}
	}(ctx, kubeClient)

	softTaint := v1.Taint{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintValue, Effect: v1.TaintEffectPreferNoSchedule}
	tryAddingTaintWithExpectedSuccess(ctx, t, stClientset, tNode, &softTaint)
	klog.Infof("softtainter SA is allowed to apply a softtaint with the right key prefix")

	tryRemovingTaintWithExpectedSuccess(ctx, t, stClientset, tNode, &softTaint)
	klog.Infof("softtainter SA is allowed to delete a softtaint with the right key prefix")

	badSoftTaint := v1.Taint{Key: "wrongKey", Value: softtainter.AppropriatelyUtilizedSoftTaintValue, Effect: v1.TaintEffectPreferNoSchedule}
	tryAddingTaintWithExpectedFailure(ctx, t, stClientset, tNode, &badSoftTaint)
	klog.Infof("softtainter SA is not allowed to apply a softtaint with a wrong key prefix")

	hardTaint := v1.Taint{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintValue, Effect: v1.TaintEffectNoSchedule}
	tryAddingTaintWithExpectedFailure(ctx, t, stClientset, tNode, &hardTaint)
	klog.Infof("softtainter SA is not allowed to apply hard taints")

	// apply wrong softtaint and hard taint as test executor
	unremovableTaints := []*v1.Taint{&badSoftTaint, &hardTaint}
	for _, taint := range unremovableTaints {
		tryAddingTaintWithExpectedSuccess(ctx, t, kubeClient, tNode, taint)
	}
	defer func(ctx context.Context, kubeClient *k8sclient.Clientset, node *v1.Node, taints []*v1.Taint) {
		for _, taint := range taints {
			tryRemovingTaintWithExpectedSuccess(ctx, t, kubeClient, tNode, taint)
		}
	}(ctx, kubeClient, tNode, unremovableTaints)

	tryRemovingTaintWithExpectedFailure(ctx, t, stClientset, tNode, &badSoftTaint)
	klog.Infof("softtainter SA is not allowed to remove a softtaint with a wrong key prefix")

	tryRemovingTaintWithExpectedFailure(ctx, t, stClientset, tNode, &hardTaint)
	klog.Infof("softtainter SA is not allowed to remove a hard taint")
}

// testPodDescheduling tests that descheduler respects PDB (Pod Disruption Budget) constraints.
// 1. Cordon all nodes
// 2. Uncordon node0 (pods schedule there)
// 3. Create 12 test pods
// 4. Create PDB with min-available=11
// 5. Patch descheduler mode to Automatic
// 6. Uncordon node1 (forces eviction attempts)
// 7. Check descheduler logs for PDB prevention error
func testPodDescheduling(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	deschClient := GetDeschedulerClient()

	// Skip on SNO clusters before creating any test resources, mirroring testPDBCompliance
	allNodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Unable to get nodes: %v", err)
	}

	var workerNodes []corev1.Node
	for _, node := range allNodes.Items {
		_, isWorker := node.Labels["node-role.kubernetes.io/worker"]
		if isWorker {
			workerNodes = append(workerNodes, node)
		}
	}

	if len(workerNodes) < 2 {
		t.Skipf("Skipping test on SNO cluster - requires at least 2 worker nodes (got %d)", len(workerNodes))
	}

	// Each mode flip rolls the operand; keep those rolls off the deployment
	// shared with the rest of the suite (see resetOperandDeployment).
	if err := resetOperandDeployment(ctx, kubeClient, deschClient); err != nil {
		t.Fatalf("Unable to reset the operand deployment: %v", err)
	}

	// The test patches the existing "cluster" CR; make sure it exists.
	if err := ensureOperandRunning(ctx, kubeClient, deschClient); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	testNamespace := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "e2e-testdescheduling"}}
	if _, err := kubeClient.CoreV1().Namespaces().Create(ctx, testNamespace, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Unable to create ns %v", testNamespace.Name)
	}
	defer cleanupTestNamespace(t, ctx, kubeClient, testNamespace.Name)

	// Run the fixture in Predictive mode until the PDB exists: the 10s
	// PodLifeTime in Automatic mode could evict fixture pods before the PDB
	// is created. Upsert the full spec so the test does not depend on the CR
	// state left by whichever test ran before it.
	err = createKubeDeschedulerAndWait(ctx, kubeClient, deschClient, buildKubeDescheduler(func(kd *descv1.KubeDescheduler) {
		kd.Spec.Mode = descv1.Predictive
		kd.Spec.Profiles = []descv1.DeschedulerProfile{descv1.LifecycleAndUtilization}
		kd.Spec.ProfileCustomizations = &descv1.ProfileCustomizations{
			PodLifetime: &metav1.Duration{Duration: 10 * time.Second},
		}
	}))
	if err != nil {
		t.Fatalf("Unable to upsert the KubeDescheduler CR in Predictive mode: %v", err)
	}
	// The upsert wait passes on the old pod mid-rollout; wait for the full
	// rollout so the fixture is created once Predictive is running.
	if err := waitForDeploymentRollout(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName); err != nil {
		t.Fatalf("Failed waiting for the operand rollout in Predictive mode: %v", err)
	}

	originalStates := make(map[string]bool)
	for _, node := range workerNodes {
		originalStates[node.Name] = node.Spec.Unschedulable
	}

	changedNodes := []string{}

	defer func() {
		// Use fresh cleanup context independent of test context
		// so restoration can complete even if test context times out
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cleanupCancel()

		// Only restore nodes that were actually changed
		for _, nodeName := range changedNodes {
			patch := []byte(fmt.Sprintf(`[{"op":"add","path":"/spec/unschedulable","value":%v}]`, originalStates[nodeName]))
			if _, err := kubeClient.CoreV1().Nodes().Patch(cleanupCtx, nodeName, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
				t.Errorf("Cleanup: Failed to restore node %s to original state: %v", nodeName, err)
			} else {
				klog.Infof("Cleanup: Restored node %s to original schedulable state: %v", nodeName, !originalStates[nodeName])
			}
		}
	}()

	for _, node := range workerNodes {
		if !node.Spec.Unschedulable {
			patch := []byte(`[{"op":"add","path":"/spec/unschedulable","value":true}]`)
			if _, err := kubeClient.CoreV1().Nodes().Patch(ctx, node.Name, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
				t.Fatalf("Unable to cordon node %s: %v", node.Name, err)
			}
			changedNodes = append(changedNodes, node.Name)
		}
	}

	uncordonPatch := []byte(`[{"op":"add","path":"/spec/unschedulable","value":false}]`)
	if _, err := kubeClient.CoreV1().Nodes().Patch(ctx, workerNodes[0].Name, types.JSONPatchType, uncordonPatch, metav1.PatchOptions{}); err != nil {
		t.Fatalf("Unable to uncordon node %s: %v", workerNodes[0].Name, err)
	}
	changedNodes = append(changedNodes, workerNodes[0].Name)

	err = wait.PollUntilContextTimeout(ctx, 1*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		node, err := kubeClient.CoreV1().Nodes().Get(ctx, workerNodes[0].Name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return !node.Spec.Unschedulable, nil
	})
	if err != nil {
		t.Fatalf("Timeout waiting for node %s to be uncordoned", workerNodes[0].Name)
	}

	deploymentObj := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace.Name,
			Name:      "test-pdb-pods",
			Labels:    map[string]string{"app": "test-pdb-pods"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: utilpointer.Int32(12),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "test-pdb-pods"},
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "test-pdb-pods"},
				},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: utilpointer.BoolPtr(true),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Containers: []corev1.Container{{
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: utilpointer.BoolPtr(false),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{
									"ALL",
								},
							},
						},
						Name:            "pause",
						ImagePullPolicy: "Always",
						Image:           "registry.k8s.io/pause",
						Ports:           []corev1.ContainerPort{{ContainerPort: 80}},
					}},
				},
			},
		},
	}
	if _, err := kubeClient.AppsV1().Deployments(testNamespace.Name).Create(ctx, deploymentObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Unable to create deployment: %v", err)
	}
	defer kubeClient.AppsV1().Deployments(testNamespace.Name).Delete(ctx, deploymentObj.Name, metav1.DeleteOptions{})

	waitForPodsRunning(ctx, t, kubeClient, map[string]string{"app": "test-pdb-pods"}, 12, testNamespace.Name)

	minAvailable := intstr.FromInt(11)
	pdbObj := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pdb-pods",
			Namespace: testNamespace.Name,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "test-pdb-pods"},
			},
		},
	}
	if _, err := kubeClient.PolicyV1().PodDisruptionBudgets(testNamespace.Name).Create(ctx, pdbObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Unable to create PDB: %v", err)
	}
	defer func() {
		if err := kubeClient.PolicyV1().PodDisruptionBudgets(testNamespace.Name).Delete(ctx, pdbObj.Name, metav1.DeleteOptions{}); err != nil {
			t.Errorf("Failed to delete PDB %s/%s: %v", testNamespace.Name, pdbObj.Name, err)
		}
	}()

	// Flip to Automatic with the same explicit spec, scoped to the fixture
	// namespace so pods in other namespaces do not become eviction
	// candidates during the test.
	err = createKubeDeschedulerAndWait(ctx, kubeClient, deschClient, buildKubeDescheduler(func(kd *descv1.KubeDescheduler) {
		kd.Spec.Mode = descv1.Automatic
		kd.Spec.Profiles = []descv1.DeschedulerProfile{descv1.LifecycleAndUtilization}
		kd.Spec.ProfileCustomizations = &descv1.ProfileCustomizations{
			PodLifetime: &metav1.Duration{Duration: 10 * time.Second},
			Namespaces: descv1.Namespaces{
				Included: []string{testNamespace.Name},
			},
		}
	}))
	if err != nil {
		t.Fatalf("Unable to upsert the KubeDescheduler CR in Automatic mode: %v", err)
	}

	// Wait for the full rollout before reading logs: the old pod stays Running
	// until the replacement is ready, so the log check could otherwise read
	// the terminating pod's logs.
	t.Logf("Waiting for the operand rollout in Automatic mode...")
	if err := waitForDeploymentRollout(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName); err != nil {
		t.Fatalf("Failed waiting for the operand rollout in Automatic mode: %v", err)
	}

	if len(workerNodes) > 1 {
		if _, err := kubeClient.CoreV1().Nodes().Patch(ctx, workerNodes[1].Name, types.JSONPatchType, uncordonPatch, metav1.PatchOptions{}); err != nil {
			t.Fatalf("Unable to uncordon node %s: %v", workerNodes[1].Name, err)
		}
		changedNodes = append(changedNodes, workerNodes[1].Name)
	}

	o.Eventually(func() bool {
		klog.V(2).Info("Checking descheduler pod logs for PDB prevention error")

		deschedulerPods, err := kubeClient.CoreV1().Pods(operatorclient.OperatorNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: deschedulerLabel,
		})
		if err != nil {
			klog.Errorf("Unable to get descheduler pods: %v", err)
			return false
		}
		if len(deschedulerPods.Items) == 0 {
			return false
		}

		deschedulerPod := &deschedulerPods.Items[0]
		logOpts := &corev1.PodLogOptions{
			Container: "openshift-descheduler",
		}
		req := kubeClient.CoreV1().Pods(operatorclient.OperatorNamespace).GetLogs(deschedulerPod.Name, logOpts)
		logs, err := req.Stream(ctx)
		if err != nil {
			return false
		}
		defer func() {
			if err := logs.Close(); err != nil {
				klog.Warningf("Failed to close descheduler log stream: %v", err)
			}
		}()

		logBytes, err := io.ReadAll(logs)
		if err != nil {
			klog.Warningf("Failed to read all logs: %v", err)
			return false
		}
		logContent := string(logBytes)

		hasError := strings.Contains(logContent, "Error evicting pod") || strings.Contains(logContent, "error evicting")
		hasPDB := strings.Contains(logContent, "Cannot evict pod") || strings.Contains(logContent, "disruption budget")

		if hasError && hasPDB {
			return true
		}
		return false
	}).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(o.BeTrue(), "Descheduler should respect PDB constraints")
}

// testMetricsService tests that the metrics service exists and is properly configured.
// This function works with both standard Go testing and Ginkgo.
func testMetricsService(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	// The metrics Service only exists once a KubeDescheduler CR deploys the operand.
	if err := ensureOperandRunning(ctx, kubeClient, GetDeschedulerClient()); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	// Get expected resources from bindata
	metricsService := getMetricsService()

	// Extract pod labels from deployment spec and validate there's exactly one label selector
	deployment := getDeschedulerDeployment()
	podLabels := deployment.Spec.Template.Labels
	if len(podLabels) != 1 {
		t.Fatalf("Expected exactly one label selector for descheduler pods, got %d", len(podLabels))
	}

	// Get the metrics port (must be exactly one port)
	if len(metricsService.Spec.Ports) != 1 {
		t.Fatalf("Expected exactly one port in metrics service, got %d", len(metricsService.Spec.Ports))
	}
	metricsPort := metricsService.Spec.Ports[0]

	testMetricsServiceExists(t, ctx, kubeClient, metricsService.Name, metricsService.Labels, metricsPort)
}

// testServiceMonitor tests that the ServiceMonitor exists and is properly configured.
// This function works with both standard Go testing and Ginkgo.
func testServiceMonitor(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	// The ServiceMonitor only exists once a KubeDescheduler CR deploys the operand.
	if err := ensureOperandRunning(ctx, kubeClient, GetDeschedulerClient()); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	// Get expected resources from bindata
	metricsService := getMetricsService()
	serviceMonitor := getServiceMonitor()

	testServiceMonitorExists(t, ctx, kubeClient, serviceMonitor.Name, metricsService.Labels)
}

// testPrometheusTarget tests that the Prometheus target is up and running.
// This function works with both standard Go testing and Ginkgo.
func testPrometheusTarget(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	// The Prometheus target only exists once a KubeDescheduler CR deploys the operand.
	if err := ensureOperandRunning(ctx, kubeClient, GetDeschedulerClient()); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	// Get expected resources from bindata
	metricsService := getMetricsService()
	serviceMonitor := getServiceMonitor()
	deployment := getDeschedulerDeployment()

	// Extract pod labels from deployment spec and validate there's exactly one label selector
	podLabels := deployment.Spec.Template.Labels
	if len(podLabels) != 1 {
		t.Fatalf("Expected exactly one label selector for descheduler pods, got %d", len(podLabels))
	}

	// Get the metrics port (must be exactly one port)
	if len(metricsService.Spec.Ports) != 1 {
		t.Fatalf("Expected exactly one port in metrics service, got %d", len(metricsService.Spec.Ports))
	}
	metricsPort := metricsService.Spec.Ports[0]

	testPrometheusTargetUp(t, ctx, kubeClient, serviceMonitor.Name, metricsService.Name, metricsService.Labels, metricsPort, podLabels)
}

// testMetricsData tests that metrics data is available and has expected content.
// This function works with both standard Go testing and Ginkgo.
func testMetricsData(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset) {
	// The metrics endpoint only exists once a KubeDescheduler CR deploys the operand.
	if err := ensureOperandRunning(ctx, kubeClient, GetDeschedulerClient()); err != nil {
		t.Fatalf("Unable to ensure a running descheduler operand: %v", err)
	}

	deployment := getDeschedulerDeployment()

	// Extract pod labels from deployment spec and validate there's exactly one label selector
	podLabels := deployment.Spec.Template.Labels
	if len(podLabels) != 1 {
		t.Fatalf("Expected exactly one label selector for descheduler pods, got %d", len(podLabels))
	}

	testMetricsDataAvailable(t, ctx, kubeClient, podLabels)
}

// cleanupTestNamespace deletes the test namespace.
// This function works with both standard Go testing and Ginkgo.
func cleanupTestNamespace(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset, testNamespace string) {
	if testNamespace == "" {
		return
	}
	klog.Infof("Cleaning up test namespace: %s", testNamespace)
	if err := kubeClient.CoreV1().Namespaces().Delete(ctx, testNamespace, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("Failed to delete namespace %s: %v", testNamespace, err)
	}
	o.Eventually(func() bool {
		_, err := kubeClient.CoreV1().Namespaces().Get(ctx, testNamespace, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true
		}
		return false
	}, time.Minute, 1*time.Second).Should(o.BeTrue(), "namespace not deleted after timeout")
}

func waitForPodRunningByNamePrefix(ctx context.Context, kubeClient *k8sclient.Clientset, namespace, nameprefix, excludedprefix string, timeout time.Duration) (*v1.Pod, error) {
	var expectedPod *corev1.Pod
	// Wait until the expected pod is running
	o.Eventually(func() bool {
		klog.Infof("Listing pods...")
		podItems, err := kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			klog.Errorf("Unable to list pods: %v", err)
			return false
		}
		for _, pod := range podItems.Items {
			if !strings.HasPrefix(pod.Name, nameprefix) || (excludedprefix != "" && strings.HasPrefix(pod.Name, excludedprefix)) {
				continue
			}
			klog.Infof("Checking pod: %v, phase: %v, deletionTS: %v\n", pod.Name, pod.Status.Phase, pod.GetDeletionTimestamp())
			if pod.Status.Phase == corev1.PodRunning && pod.GetDeletionTimestamp() == nil {
				expectedPod = pod.DeepCopy()
				return true
			}
		}
		return false
	}).WithTimeout(timeout).WithPolling(5 * time.Second).Should(o.BeTrue())
	return expectedPod, nil
}

// waitForOperatorPSIEnv waits until the operator deployment runs with the
// PSI check disabled.
func waitForOperatorPSIEnv(ctx context.Context, kubeClient *k8sclient.Clientset) error {
	return waitForOperatorDeploymentEnv(ctx, kubeClient, EXPERIMENTAL_DISABLE_PSI_CHECK, "true")
}

// waitForOperatorDeploymentEnv waits until the operator deployment pod template
// carries the given env var value and the current generation is fully rolled
// out, so the running operator pod was started with it. A successful write on
// the CSV or the Deployment alone does not establish that the running operator
// picked the value up, and when OLM manages the operator the CSV change is
// propagated to the Deployment asynchronously, so waiting on the rollout state
// alone can return before the Deployment changes at all.
func waitForOperatorDeploymentEnv(ctx context.Context, kubeClient *k8sclient.Clientset, name, value string) error {
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		deployment, err := kubeClient.AppsV1().Deployments(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperandName+"-operator", metav1.GetOptions{})
		if err != nil {
			klog.Warningf("Failed to get deployment %s/%s: %v", operatorclient.OperatorNamespace, operatorclient.OperandName+"-operator", err)
			return false, nil
		}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			for _, envVar := range container.Env {
				if envVar.Name == name && envVar.Value == value {
					return true, nil
				}
			}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("timed out waiting for the operator deployment to carry %s=%s: %w", name, value, err)
	}
	return waitForDeploymentRollout(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName+"-operator")
}

// waitForDeploymentRollout waits until the deployment's current generation is
// fully rolled out, so changes applied to the pod template (e.g. env vars) are
// in effect on the running pods.
func waitForDeploymentRollout(ctx context.Context, kubeClient *k8sclient.Clientset, namespace, name string) error {
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		deployment, err := kubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			klog.Warningf("Failed to get deployment %s/%s: %v", namespace, name, err)
			return false, nil
		}
		if deployment.Status.ObservedGeneration < deployment.Generation {
			return false, nil
		}
		replicas := int32(1)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		// Require the total replica count too: with one replica the old pod
		// still counts as available while the updated pod comes up.
		return deployment.Status.Replicas == replicas && deployment.Status.UpdatedReplicas == replicas && deployment.Status.AvailableReplicas == replicas, nil
	})
}

func waitForPodsRunning(ctx context.Context, t testing.TB, clientSet *k8sclient.Clientset, labelMap map[string]string, desireRunningPodNum int, namespace string) {
	o.Eventually(func() bool {
		podList, err := clientSet.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(labelMap).String(),
		})
		if err != nil {
			return false
		}
		if len(podList.Items) != desireRunningPodNum {
			t.Logf("Waiting for %v pods to be running, got %v instead", desireRunningPodNum, len(podList.Items))
			return false
		}

		notRunning := 0
		for _, pod := range podList.Items {
			if pod.Status.Phase != v1.PodRunning {
				t.Logf("Pod %v not running yet, is %v instead. Conditions: %v", pod.Name, pod.Status.Phase, pod.Status.Conditions)
				notRunning++
			}
		}

		if notRunning > 0 {
			t.Logf("%d pods not yet Running, waiting...", notRunning)
			return false
		}

		t.Logf("All %d pods are now Running", desireRunningPodNum)
		return true
	}).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(o.BeTrue(), "Not all pods reached Running state within timeout")
}

func waitForPodGoneByNamePrefix(ctx context.Context, kubeClient *k8sclient.Clientset, namespace, nameprefix, excludedprefix string) error {
	// Wait until a no pods match nameprefix
	o.Eventually(func() bool {
		klog.Infof("Listing pods...")
		podItems, err := kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			klog.Errorf("Unable to list pods: %v", err)
			return false
		}
		for _, pod := range podItems.Items {
			if !strings.HasPrefix(pod.Name, nameprefix) || (excludedprefix != "" && strings.HasPrefix(pod.Name, excludedprefix)) {
				continue
			}
			klog.Infof("Found pod: %v, phase: %v, deletionTS: %v\n", pod.Name, pod.Status.Phase, pod.GetDeletionTimestamp())
			return false
		}
		return true
	}).WithTimeout(1 * time.Minute).WithPolling(5 * time.Second).Should(o.BeTrue())
	return nil
}

func checkSoftTainterObjects(ctx context.Context, kubeClient *k8sclient.Clientset, namespace string, expected bool) error {
	var obj runtime.Object
	var err error

	obj, err = kubeClient.AppsV1().Deployments(namespace).Get(ctx, softTainterDeploymentName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.CoreV1().ServiceAccounts(namespace).Get(ctx, softTainterServiceAccountName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().ClusterRoles().Get(ctx, softTainterClusterRoleName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().ClusterRoleBindings().Get(ctx, softTainterClusterRoleBindingName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().ClusterRoleBindings().Get(ctx, softTainterClusterMonitoringViewClusterRoleBinding, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().Roles(namespace).Get(ctx, softTainterRoleName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().RoleBindings(namespace).Get(ctx, softTainterRoleBindingName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, softTainterValidatingAdmissionPolicyName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, softTainterValidatingAdmissionPolicyBindingName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}

	return nil

}

func checkDeschedulerOperandObjects(ctx context.Context, kubeClient *k8sclient.Clientset, namespace string, expected bool) error {
	var obj runtime.Object
	var err error

	obj, err = kubeClient.CoreV1().ServiceAccounts(namespace).Get(ctx, deschedulerOperandServiceAccountName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().ClusterRoles().Get(ctx, deschedulerOperandClusterRoleName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().ClusterRoleBindings().Get(ctx, deschedulerOperandClusterRoleBindingName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().Roles(namespace).Get(ctx, deschedulerOperandRoleName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}
	obj, err = kubeClient.RbacV1().RoleBindings(namespace).Get(ctx, deschedulerOperandRoleBindingName, metav1.GetOptions{})
	if cerr := checkExpected(expected, obj, err); cerr != nil {
		return cerr
	}

	return nil

}

func checkExpected(expected bool, obj runtime.Object, err error) error {
	if err != nil {
		if expected {
			return err
		} else {
			if apierrors.IsNotFound(err) {
				return nil
			} else {
				return err
			}
		}
	} else {
		if expected {
			return nil
		} else {
			metaObj, merr := meta.Accessor(obj)
			if merr != nil {
				return fmt.Errorf("cannot get metadata: %w", merr)
			}
			return fmt.Errorf("Found unxepected %v %v", obj.GetObjectKind().GroupVersionKind().String(), metaObj.GetName())
		}
	}
}

func applySoftTaints(ctx context.Context, kubeClient *k8sclient.Clientset) error {
	softTaint := v1.Taint{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintValue, Effect: v1.TaintEffectPreferNoSchedule}
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: workersLabelSelector})
	if err != nil {
		return err
	}
	for _, node := range nodes.Items {
		tNode, updated, terr := taints.AddOrUpdateTaint(&node, &softTaint)
		if terr != nil {
			return terr
		}
		if updated {
			uerr := updateNodeAndRetryOnConflicts(ctx, kubeClient, tNode, metav1.UpdateOptions{})
			if uerr != nil {
				return uerr
			}
		}
	}
	return nil
}

func removeSoftTaints(ctx context.Context, kubeClient *k8sclient.Clientset) error {
	softTaint := v1.Taint{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintValue, Effect: v1.TaintEffectPreferNoSchedule}
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: workersLabelSelector})
	if err != nil {
		return err
	}
	for _, node := range nodes.Items {
		tNode, updated, terr := taints.RemoveTaint(&node, &softTaint)
		if terr != nil {
			return terr
		}
		if updated {
			uerr := updateNodeAndRetryOnConflicts(ctx, kubeClient, tNode, metav1.UpdateOptions{})
			if uerr != nil {
				return uerr
			}
		}
	}
	return nil
}

func tryUpdatingTaintWithExpectation(ctx context.Context, t testing.TB, clientSet *k8sclient.Clientset, node *corev1.Node, taint *corev1.Taint, add, expectedSuccess bool) {
	rnode, err := clientSet.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed refreshing node: %v", err)
	}
	var tNode *corev1.Node
	var updated bool
	var tErr error
	var taintOperation string
	if add {
		tNode, updated, tErr = taints.AddOrUpdateTaint(rnode, taint)
		if tErr != nil {
			t.Fatalf("Failed applying taint: %v", tErr)
		}
		taintOperation = "apply"
	} else {
		tNode, updated, tErr = taints.RemoveTaint(rnode, taint)
		if tErr != nil {
			t.Fatalf("Failed removing taint: %v", tErr)
		}
		taintOperation = "remove"
	}
	if updated {
		uerr := updateNodeAndRetryOnConflicts(ctx, clientSet, tNode, metav1.UpdateOptions{})
		if expectedSuccess {
			if uerr != nil {
				t.Fatalf("Failed trying to %v taint to node: %v: %v", taintOperation, tNode.Name, uerr)
			}
		} else {
			expectedErr := fmt.Sprintf(
				"is forbidden: ValidatingAdmissionPolicy '%v' with binding '%v' denied request: User system:serviceaccount:%v:%v is",
				softTainterValidatingAdmissionPolicyName,
				softTainterValidatingAdmissionPolicyBindingName,
				operatorclient.OperatorNamespace,
				softTainterServiceAccountName)
			if uerr == nil {
				t.Fatalf("softtaint SA was allowed to %v taint %v, %v to node: %v", taintOperation, taint.Key, taint.Effect, tNode.Name)
			} else if !strings.Contains(uerr.Error(), expectedErr) {
				t.Fatalf("unexpected error: %v", uerr)
			}
		}
	} else {
		t.Fatalf("trying to %v taint %v, %v on/from node %v produces no changes", taintOperation, taint.Key, taint.Effect, tNode.Name)
	}
}

func tryAddingTaintWithExpectedSuccess(ctx context.Context, t testing.TB, clientSet *k8sclient.Clientset, node *corev1.Node, taint *corev1.Taint) {
	tryUpdatingTaintWithExpectation(ctx, t, clientSet, node, taint, true, true)
}

func tryAddingTaintWithExpectedFailure(ctx context.Context, t testing.TB, clientSet *k8sclient.Clientset, node *corev1.Node, taint *corev1.Taint) {
	tryUpdatingTaintWithExpectation(ctx, t, clientSet, node, taint, true, false)
}

func tryRemovingTaintWithExpectedSuccess(ctx context.Context, t testing.TB, clientSet *k8sclient.Clientset, node *corev1.Node, taint *corev1.Taint) {
	tryUpdatingTaintWithExpectation(ctx, t, clientSet, node, taint, false, true)
}

func tryRemovingTaintWithExpectedFailure(ctx context.Context, t testing.TB, clientSet *k8sclient.Clientset, node *corev1.Node, taint *corev1.Taint) {
	tryUpdatingTaintWithExpectation(ctx, t, clientSet, node, taint, false, false)
}

func applyKubeVirtNodeLabel(ctx context.Context, kubeClient *k8sclient.Clientset) error {
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: workersLabelSelector})
	if err != nil {
		return err
	}
	for _, node := range nodes.Items {
		if node.Labels[kubeVirtLabelKey] != kubeVirtLabelValue {
			node.Labels[kubeVirtLabelKey] = kubeVirtLabelValue
			uerr := updateNodeAndRetryOnConflicts(ctx, kubeClient, &node, metav1.UpdateOptions{})
			if uerr != nil {
				return uerr
			}
		}
	}
	return nil
}

func dropKubeVirtNodeLabel(ctx context.Context, kubeClient *k8sclient.Clientset) error {
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: workersLabelSelector})
	if err != nil {
		return err
	}
	for _, node := range nodes.Items {
		if node.Labels[kubeVirtLabelKey] == kubeVirtLabelValue {
			delete(node.Labels, kubeVirtLabelKey)
			uerr := updateNodeAndRetryOnConflicts(ctx, kubeClient, &node, metav1.UpdateOptions{})
			if uerr != nil {
				return uerr
			}
		}
	}
	return nil
}

func updateNodeAndRetryOnConflicts(ctx context.Context, kubeClient *k8sclient.Clientset, node *corev1.Node, opts metav1.UpdateOptions) error {
	uNode, uerr := kubeClient.CoreV1().Nodes().Update(ctx, node, opts)
	if uerr != nil {
		if apierrors.IsConflict(uerr) {
			if uNode.Name == "" {
				uNode, uerr = kubeClient.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
				if uerr != nil {
					return uerr
				}
			}
			node.Spec.DeepCopyInto(&uNode.Spec)
			uNode.ObjectMeta.Labels = node.ObjectMeta.Labels
			uNode.ObjectMeta.Annotations = node.ObjectMeta.Annotations
			_, err := kubeClient.CoreV1().Nodes().Update(ctx, uNode, opts)
			return err
		}
		return uerr
	}
	return nil
}

func updateDeploymentAndRetryOnConflicts(ctx context.Context, kubeClient *k8sclient.Clientset, deployment *appsv1.Deployment, opts metav1.UpdateOptions) error {
	uDeployment, uerr := kubeClient.AppsV1().Deployments(deployment.Namespace).Update(ctx, deployment, opts)
	if uerr != nil {
		if apierrors.IsConflict(uerr) {
			if uDeployment.Name == "" {
				uDeployment, uerr = kubeClient.AppsV1().Deployments(uDeployment.Namespace).Get(ctx, uDeployment.Name, metav1.GetOptions{})
				if uerr != nil {
					return uerr
				}
			}
			deployment.Spec.DeepCopyInto(&uDeployment.Spec)
			uDeployment.ObjectMeta.Labels = deployment.ObjectMeta.Labels
			uDeployment.ObjectMeta.Annotations = deployment.ObjectMeta.Annotations
			_, err := kubeClient.AppsV1().Deployments(deployment.Namespace).Update(ctx, deployment, opts)
			return err
		}
		return uerr
	}
	return nil
}

// mockPSIEnv mocks the PSI check on the operator. It returns the env var entry
// as found before the mock (nil when absent) so the caller can restore it.
func mockPSIEnv(ctx context.Context, kubeClient *k8sclient.Clientset) (*v1.EnvVar, error) {
	// When OLM manages the operator (a CSV exists in the operator namespace),
	// it reconciles the operator Deployment back to the CSV spec and reverts
	// direct Deployment patches. Set the env var on the CSV so OLM itself
	// propagates it to the Deployment.
	olmManaged, err := operatorManagedByOLM(ctx)
	if err != nil {
		return nil, err
	}
	if olmManaged {
		prev, err := csvOperatorEnvVar(ctx, EXPERIMENTAL_DISABLE_PSI_CHECK)
		if err != nil {
			return nil, err
		}
		if err := setOperatorEnvVarInCSV(ctx, EXPERIMENTAL_DISABLE_PSI_CHECK, "true"); err != nil {
			return nil, err
		}
		return prev, nil
	}
	operatorDeployment, err := kubeClient.AppsV1().Deployments(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperandName+"-operator", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var prev *v1.EnvVar
	for i, e := range operatorDeployment.Spec.Template.Spec.Containers[0].Env {
		if e.Name == EXPERIMENTAL_DISABLE_PSI_CHECK {
			prevCopy := operatorDeployment.Spec.Template.Spec.Containers[0].Env[i]
			prev = &prevCopy
			break
		}
	}
	replaced := false
	for i := range operatorDeployment.Spec.Template.Spec.Containers[0].Env {
		if operatorDeployment.Spec.Template.Spec.Containers[0].Env[i].Name == EXPERIMENTAL_DISABLE_PSI_CHECK {
			operatorDeployment.Spec.Template.Spec.Containers[0].Env[i].Value = "true"
			replaced = true
			break
		}
	}
	if !replaced {
		operatorDeployment.Spec.Template.Spec.Containers[0].Env = append(
			operatorDeployment.Spec.Template.Spec.Containers[0].Env,
			v1.EnvVar{
				Name:  EXPERIMENTAL_DISABLE_PSI_CHECK,
				Value: "true",
			})
	}
	if err := updateDeploymentAndRetryOnConflicts(ctx, kubeClient, operatorDeployment, metav1.UpdateOptions{}); err != nil {
		return nil, err
	}
	return prev, nil
}

var csvGVR = schema.GroupVersionResource{
	Group:    operatorsv1alpha1.GroupName,
	Version:  operatorsv1alpha1.GroupVersion,
	Resource: "clusterserviceversions",
}

// operatorManagedByOLM reports whether a ClusterServiceVersion exists in the
// operator namespace, meaning OLM owns the operator Deployment and reconciles
// it back to the CSV spec.
func operatorManagedByOLM(ctx context.Context) (bool, error) {
	csvs, err := GetDynamicClient().Resource(csvGVR).Namespace(operatorclient.OperatorNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list CSVs: %w", err)
	}
	return len(csvs.Items) > 0, nil
}

// csvOperatorEnvVar returns the operator container env entry with the given
// name from the CSV install spec, or nil when it is absent.
func csvOperatorEnvVar(ctx context.Context, name string) (*v1.EnvVar, error) {
	dynamicClient := GetDynamicClient()
	csvList, err := dynamicClient.Resource(csvGVR).Namespace(operatorclient.OperatorNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list CSVs: %w", err)
	}
	if len(csvList.Items) == 0 {
		return nil, fmt.Errorf("no CSV found in namespace %s", operatorclient.OperatorNamespace)
	}
	csv := csvList.Items[0]
	deployments, found, err := unstructured.NestedSlice(csv.Object, "spec", "install", "spec", "deployments")
	if err != nil {
		return nil, fmt.Errorf("failed to extract spec.install.spec.deployments from CSV %s: %w", csv.GetName(), err)
	}
	if !found || len(deployments) == 0 {
		return nil, fmt.Errorf("no deployments found in CSV %s install spec", csv.GetName())
	}
	podSpec, _, err := unstructured.NestedMap(deployments[0].(map[string]interface{}), "spec", "template", "spec")
	if err != nil {
		return nil, fmt.Errorf("failed to extract pod spec from CSV %s deployment: %w", csv.GetName(), err)
	}
	containers, _, err := unstructured.NestedSlice(podSpec, "containers")
	if err != nil || len(containers) == 0 {
		return nil, fmt.Errorf("failed to extract containers from CSV %s deployment: %v", csv.GetName(), err)
	}
	container := containers[0].(map[string]interface{})
	envVars, _, err := unstructured.NestedSlice(container, "env")
	if err != nil {
		return nil, fmt.Errorf("failed to extract container env from CSV %s deployment: %w", csv.GetName(), err)
	}
	for _, e := range envVars {
		if m, ok := e.(map[string]interface{}); ok && m["name"] == name {
			value, _ := m["value"].(string)
			return &v1.EnvVar{Name: name, Value: value}, nil
		}
	}
	return nil, nil
}

// setOperatorEnvVarInCSV sets (non-empty value) or removes (empty value) an env
// var on the operator container in the CSV install spec via a JSON patch. OLM
// propagates the change into the operator Deployment, which keeps the change
// from being reverted by CSV reconciliation.
func setOperatorEnvVarInCSV(ctx context.Context, name, value string) error {
	dynamicClient := GetDynamicClient()
	csvList, err := dynamicClient.Resource(csvGVR).Namespace(operatorclient.OperatorNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list CSVs: %w", err)
	}
	if len(csvList.Items) == 0 {
		return fmt.Errorf("no CSV found in namespace %s", operatorclient.OperatorNamespace)
	}
	csv := csvList.Items[0]
	csvName := csv.GetName()

	deployments, found, err := unstructured.NestedSlice(csv.Object, "spec", "install", "spec", "deployments")
	if err != nil {
		return fmt.Errorf("failed to extract spec.install.spec.deployments from CSV %s: %w", csvName, err)
	}
	if !found || len(deployments) == 0 {
		return fmt.Errorf("no deployments found in CSV %s install spec", csvName)
	}
	podSpec, _, err := unstructured.NestedMap(deployments[0].(map[string]interface{}), "spec", "template", "spec")
	if err != nil {
		return fmt.Errorf("failed to extract pod spec from CSV %s deployment: %w", csvName, err)
	}
	containers, _, err := unstructured.NestedSlice(podSpec, "containers")
	if err != nil || len(containers) == 0 {
		return fmt.Errorf("failed to extract containers from CSV %s deployment: %v", csvName, err)
	}
	container := containers[0].(map[string]interface{})
	envVars, _, err := unstructured.NestedSlice(container, "env")
	if err != nil {
		return fmt.Errorf("failed to extract container env from CSV %s deployment: %w", csvName, err)
	}

	envIdx := -1
	for i, e := range envVars {
		if m, ok := e.(map[string]interface{}); ok && m["name"] == name {
			envIdx = i
			break
		}
	}

	envPath := "/spec/install/spec/deployments/0/spec/template/spec/containers/0/env"
	var op map[string]interface{}
	switch {
	case value == "" && envIdx == -1:
		// nothing to remove
		return nil
	case value == "":
		op = map[string]interface{}{"op": "remove", "path": fmt.Sprintf("%s/%d", envPath, envIdx)}
	case envIdx >= 0:
		op = map[string]interface{}{"op": "replace", "path": fmt.Sprintf("%s/%d", envPath, envIdx),
			"value": map[string]string{"name": name, "value": value}}
	default:
		op = map[string]interface{}{"op": "add", "path": envPath + "/-",
			"value": map[string]string{"name": name, "value": value}}
	}

	patchBytes, err := json.Marshal([]map[string]interface{}{op})
	if err != nil {
		return fmt.Errorf("failed to marshal CSV env patch: %w", err)
	}
	if _, err := dynamicClient.Resource(csvGVR).Namespace(operatorclient.OperatorNamespace).Patch(ctx, csvName, types.JSONPatchType, patchBytes, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("failed to patch CSV %s env: %w", csvName, err)
	}
	klog.Infof("Patched CSV %s env var %s (value=%q)", csvName, name, value)
	return nil
}

// unmockPSIEnv restores the env var entry captured by mockPSIEnv. A nil entry
// removes the env var. When OLM manages the operator the restore happens on
// the CSV so OLM propagates it into the operator Deployment.
func unmockPSIEnv(ctx context.Context, kubeClient *k8sclient.Clientset, prev *v1.EnvVar) error {
	olmManaged, err := operatorManagedByOLM(ctx)
	if err != nil {
		return err
	}
	if olmManaged {
		if prev == nil {
			return setOperatorEnvVarInCSV(ctx, EXPERIMENTAL_DISABLE_PSI_CHECK, "")
		}
		return setOperatorEnvVarInCSV(ctx, EXPERIMENTAL_DISABLE_PSI_CHECK, prev.Value)
	}
	operatorDeployment, err := kubeClient.AppsV1().Deployments(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperandName+"-operator", metav1.GetOptions{})
	if err != nil {
		return err
	}
	var envVars []v1.EnvVar
	for _, e := range operatorDeployment.Spec.Template.Spec.Containers[0].Env {
		if e.Name != EXPERIMENTAL_DISABLE_PSI_CHECK {
			envVars = append(envVars, e)
		}
	}
	if prev != nil {
		envVars = append(envVars, *prev)
	}
	operatorDeployment.Spec.Template.Spec.Containers[0].Env = envVars
	return updateDeploymentAndRetryOnConflicts(ctx, kubeClient, operatorDeployment, metav1.UpdateOptions{})
}

// setupSoftTainterController sets up the common prerequisites for soft tainter tests.
// It collects cleanup functions as it progresses and runs them if any step fails.
// Returns a cleanup function that should be deferred by the caller.
func setupSoftTainterController(ctx context.Context, t testing.TB, kubeClient *k8sclient.Clientset, deschClient *deschclient.Clientset) func() {
	var cleanups []func()

	// Helper to run all cleanups in reverse order (LIFO, like defer)
	runCleanups := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}

	// label all the nodes to mock a KubeVirt deployment
	if err := applyKubeVirtNodeLabel(ctx, kubeClient); err != nil {
		t.Fatalf("Failed applying KubeVirt node label: %v", err)
	}
	cleanups = append(cleanups, func() {
		if err := dropKubeVirtNodeLabel(ctx, kubeClient); err != nil {
			t.Errorf("Failed reverting KubeVirt node label: %v", err)
		}
	})

	// patch the operator deployment to mock PSI
	prevPSIEnv, err := mockPSIEnv(ctx, kubeClient)
	if err != nil {
		runCleanups()
		t.Fatalf("Failed mocking PSI path environmental variable to the operator deployment: %v", err)
	}
	cleanups = append(cleanups, func() {
		if err := unmockPSIEnv(ctx, kubeClient, prevPSIEnv); err != nil {
			t.Errorf("Failed restoring PSI path environmental variable: %v", err)
		}
	})

	// Wait until the PSI mock reaches the operator pod template. When OLM
	// manages the operator the CSV change propagates to the Deployment
	// asynchronously, so waiting on the rollout state alone can return while
	// the Deployment is still unchanged. Then wait for the full rollout so the
	// running operator pod carries the env var: applying the KubeVirt profile
	// CR before that lets the old operator pod reject the profile (PSI check)
	// and scale the operand down, delaying the soft tainter deployment until
	// the new pod resyncs.
	if err := waitForOperatorPSIEnv(ctx, kubeClient); err != nil {
		runCleanups()
		t.Fatalf("Failed waiting for the PSI mock to reach the operator deployment: %v", err)
	}
	if err := waitForDeploymentRollout(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName+"-operator"); err != nil {
		runCleanups()
		t.Fatalf("Failed waiting for the operator deployment rollout after PSI mock: %v", err)
	}

	// The KubeVirt profile relies on Prometheus metrics and the operator refuses
	// to reconcile it when the operator namespace lacks the cluster-monitoring
	// label. Fail early instead of timing out waiting for the soft tainter.
	ns, err := kubeClient.CoreV1().Namespaces().Get(ctx, operatorclient.OperatorNamespace, metav1.GetOptions{})
	if err != nil {
		runCleanups()
		t.Fatalf("Unable to get namespace %s: %v", operatorclient.OperatorNamespace, err)
	}
	if ns.Labels[operatorclient.OpenshiftClusterMonitoringLabelKey] != operatorclient.OpenshiftClusterMonitoringLabelValue {
		runCleanups()
		t.Fatalf("namespace %s lacks the %s=%s label required by the KubeVirt profile",
			operatorclient.OperatorNamespace, operatorclient.OpenshiftClusterMonitoringLabelKey, operatorclient.OpenshiftClusterMonitoringLabelValue)
	}

	// wait for descheduler operand pod to be running
	deschOpPod, err := waitForPodRunningByNamePrefix(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.OperandName, operatorclient.OperandName+"-operator", 2*time.Minute)
	if err != nil {
		runCleanups()
		t.Fatalf("Unable to wait for the Descheduler operand pod to run")
	}
	klog.Infof("Descheduler pod running in %v", deschOpPod.Name)

	// apply devKubeVirtRelieveAndMigrate CR for the operator
	if err := operatorConfigsAppliers[kubeVirtRelieveAndMigrateConf](ctx, deschClient); err != nil {
		runCleanups()
		t.Fatalf("Unable to apply a CR for Descheduler operator: %v", err)
	}
	klog.Infof("Descheduler operator is now configured with devKubeVirtRelieveAndMigrate profile")
	cleanups = append(cleanups, func() {
		if err := operatorConfigsAppliers[baseConf](ctx, deschClient); err != nil {
			t.Errorf("Failed restoring base profile: %v", err)
		}
	})

	// wait for softtainter pod to be running
	stPod, err := waitForPodRunningByNamePrefix(ctx, kubeClient, operatorclient.OperatorNamespace, operatorclient.SoftTainterOperandName, "", 5*time.Minute)
	if err != nil {
		runCleanups()
		t.Fatalf("Unable to wait for the softtainter pod to run")
	}
	klog.Infof("SoftTainter pod running in %v", stPod.Name)

	// Return cleanup function that runs all cleanups in reverse order
	return runCleanups
}

// testMetricsServiceExists verifies that the metrics service exists
func testMetricsServiceExists(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset, serviceName string, expectedLabels map[string]string, expectedPort corev1.ServicePort) {
	klog.Infof("Verifying metrics service exists")

	// Get the actual service from the cluster
	service, err := kubeClient.CoreV1().Services(operatorclient.OperatorNamespace).Get(ctx, serviceName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "metrics service should exist")

	// Verify service has the correct labels
	for key, value := range expectedLabels {
		o.Expect(service.Labels).To(o.HaveKeyWithValue(key, value), "service should have label %s=%s", key, value)
	}

	// Verify service exposes the expected port
	o.Expect(service.Spec.Ports).NotTo(o.BeEmpty(), "service should have at least one port")
	found := false
	for _, actualPort := range service.Spec.Ports {
		if actualPort.Name == expectedPort.Name && actualPort.Port == expectedPort.Port {
			found = true
			break
		}
	}
	o.Expect(found).To(o.BeTrue(), "service should expose port %s on port %d", expectedPort.Name, expectedPort.Port)

	klog.Infof("Metrics service verified successfully")
}

// testServiceMonitorExists verifies that the ServiceMonitor exists and its selector matches the service labels
func testServiceMonitorExists(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset, serviceMonitorName string, expectedServiceLabels map[string]string) {
	klog.Infof("Verifying ServiceMonitor exists")

	// Get monitoring client to access ServiceMonitor (CRD from prometheus-operator)
	monitoringClient := GetMonitoringClient()

	// Get the ServiceMonitor
	serviceMonitor, err := monitoringClient.MonitoringV1().ServiceMonitors(operatorclient.OperatorNamespace).
		Get(ctx, serviceMonitorName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "ServiceMonitor should exist")

	// Verify ServiceMonitor has the correct spec
	o.Expect(serviceMonitor.Spec.Selector).NotTo(o.BeNil(), "ServiceMonitor should have selector")
	o.Expect(serviceMonitor.Spec.Selector.MatchLabels).NotTo(o.BeNil(), "selector should have matchLabels")

	// Verify ServiceMonitor selector matches the service labels
	for key, value := range expectedServiceLabels {
		o.Expect(serviceMonitor.Spec.Selector.MatchLabels).To(o.HaveKeyWithValue(key, value), "ServiceMonitor selector should match service label %s=%s", key, value)
	}

	klog.Infof("ServiceMonitor verified successfully")
}

// testPrometheusTargetUp verifies that the Prometheus target is up and scraping metrics
func testPrometheusTargetUp(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset, serviceMonitorName string, metricsServiceName string, serviceLabels map[string]string, metricsPort corev1.ServicePort, podLabels map[string]string) {
	klog.Infof("Verifying Prometheus target is up")

	// Get the Prometheus token for authentication
	token, err := getPrometheusToken(ctx, kubeClient, podLabels)
	o.Expect(err).NotTo(o.HaveOccurred(), "should get Prometheus token")

	// Get the Route client
	routeClient := GetRouteClient()

	// Query Prometheus targets API
	klog.Infof("Querying Prometheus for descheduler target status")

	o.Eventually(func() bool {
		// First, get all EndpointSlices matching the service labels
		endpointAddresses, err := getEndpointAddressesForService(ctx, kubeClient, operatorclient.OperatorNamespace, serviceLabels)
		if err != nil {
			klog.Errorf("Failed to get endpoint addresses: %v", err)
			return false
		}

		if len(endpointAddresses) == 0 {
			klog.Infof("No endpoints found for service yet, waiting...")
			return false
		}

		klog.Infof("Found %d endpoint(s) for service", len(endpointAddresses))

		// Query each endpoint individually
		allEndpointsHealthy := true
		for _, endpointIP := range endpointAddresses {
			// Construct the instance string as "IP:port"
			instance := fmt.Sprintf("%s:%d", endpointIP, metricsPort.TargetPort.IntVal)

			klog.Infof("Querying Prometheus for instance: %s", instance)

			result, err := queryPrometheusTarget(ctx, kubeClient, routeClient, token, serviceMonitorName, instance)
			if err != nil {
				klog.Errorf("Failed to query Prometheus target for instance %s: %v", instance, err)
				allEndpointsHealthy = false
				continue
			}

			// Check if we got any results (target exists)
			if len(result.Data.Result) == 0 {
				klog.Infof("Target for instance %s not found yet in Prometheus, waiting...", instance)
				allEndpointsHealthy = false
				continue
			}

			// The 'up' metric returns 1 if target is healthy, 0 if down
			series := result.Data.Result[0]
			if len(series.Value) < 2 {
				klog.Warningf("Instance %s: unexpected metric value format: %v", instance, series.Value)
				allEndpointsHealthy = false
				continue
			}

			valueStr, ok := series.Value[1].(string)
			if !ok {
				klog.Warningf("Instance %s: metric value is not a string: %v", instance, series.Value[1])
				allEndpointsHealthy = false
				continue
			}

			klog.Infof("Instance %s: up=%s, labels=%v", instance, valueStr, series.Metric)

			if valueStr != "1" {
				klog.Warningf("Instance %s is not up yet", instance)
				allEndpointsHealthy = false
			} else {
				klog.Infof("Instance %s is healthy", instance)
			}
		}

		if allEndpointsHealthy {
			klog.Infof("All endpoints have healthy Prometheus targets")
			return true
		}

		klog.Warningf("Not all endpoints are healthy yet, waiting...")
		return false
	}, 5*time.Minute, 10*time.Second).Should(o.BeTrue(), "Prometheus target should be up")

	klog.Infof("Prometheus target verified successfully")
}

// testMetricsDataAvailable verifies that specific metrics are available and have data
func testMetricsDataAvailable(t testing.TB, ctx context.Context, kubeClient *k8sclient.Clientset, podLabels map[string]string) {
	klog.Infof("Verifying metrics data is available")

	// Get the Prometheus token for authentication
	token, err := getPrometheusToken(ctx, kubeClient, podLabels)
	o.Expect(err).NotTo(o.HaveOccurred(), "should get Prometheus token")

	// Get the Route client
	routeClient := GetRouteClient()

	// Query for the specific metric
	metricQuery := `descheduler_descheduler_loop_duration_seconds_bucket`

	klog.Infof("Querying Prometheus for metric: %s", metricQuery)

	o.Eventually(func() bool {
		result, err := queryPrometheusMetric(ctx, kubeClient, routeClient, token, metricQuery)
		if err != nil {
			klog.Errorf("Failed to query Prometheus metric: %v", err)
			return false
		}

		// Check if we have any results
		if len(result.Data.Result) == 0 {
			klog.Infof("No results found for metric %s yet, waiting...", metricQuery)
			return false
		}

		// Verify we have data
		klog.Infof("Found %d metric series for %s", len(result.Data.Result), metricQuery)
		for i, series := range result.Data.Result {
			if len(series.Value) > 0 {
				klog.Infof("Series %d: metric=%v, value=%v", i, series.Metric, series.Value)
			}
		}

		return true
	}, 5*time.Minute, 10*time.Second).Should(o.BeTrue(), "Metric data should be available")

	klog.Infof("Metrics data verified successfully")
}
