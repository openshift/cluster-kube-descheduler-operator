package operator

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/clock"
	utilptr "k8s.io/utils/ptr"

	fakeconfigv1client "github.com/openshift/client-go/config/clientset/versioned/fake"
	configv1informers "github.com/openshift/client-go/config/informers/externalversions"
	deschedulerv1 "github.com/openshift/cluster-kube-descheduler-operator/pkg/apis/descheduler/v1"
	operatorconfigclient "github.com/openshift/cluster-kube-descheduler-operator/pkg/generated/clientset/versioned"
	operatorconfigclientfake "github.com/openshift/cluster-kube-descheduler-operator/pkg/generated/clientset/versioned/fake"
	operatorclientinformers "github.com/openshift/cluster-kube-descheduler-operator/pkg/generated/informers/externalversions"
	"github.com/openshift/cluster-kube-descheduler-operator/pkg/operator/configobservation/configobservercontroller"
	"github.com/openshift/cluster-kube-descheduler-operator/pkg/operator/operatorclient"
	"github.com/openshift/cluster-kube-descheduler-operator/pkg/operator/resourcesynccontroller"
	bindata "github.com/openshift/cluster-kube-descheduler-operator/pkg/operator/testdata"
	"github.com/openshift/cluster-kube-descheduler-operator/pkg/softtainter"
	coreinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/util/workqueue"
)

var configLowNodeUtilization = &configv1.Scheduler{
	ObjectMeta: metav1.ObjectMeta{
		Name: "cluster",
	},
	Spec: configv1.SchedulerSpec{Policy: configv1.ConfigMapNameReference{Name: ""},
		Profile: configv1.LowNodeUtilization,
	},
}

var configHighNodeUtilization = &configv1.Scheduler{
	ObjectMeta: metav1.ObjectMeta{
		Name: "cluster",
	},
	Spec: configv1.SchedulerSpec{Policy: configv1.ConfigMapNameReference{Name: ""},
		Profile: configv1.HighNodeUtilization,
	},
}

func initTargetConfigReconciler(ctx context.Context, kubeClientObjects, configObjects, deschedulerObjects []runtime.Object) (*TargetConfigReconciler, operatorconfigclient.Interface) {
	fakeKubeClient := fake.NewSimpleClientset(kubeClientObjects...)

	// Add a reactor to handle UpdateScale and update the deployment using the tracker
	fakeKubeClient.PrependReactor("update", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
		updateAction := action.(clienttesting.UpdateAction)
		if updateAction.GetSubresource() == "scale" {
			scale := updateAction.GetObject().(*autoscalingv1.Scale)
			// Get the deployment from the tracker
			gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
			obj, err := fakeKubeClient.Tracker().Get(gvr, operatorclient.OperatorNamespace, operatorclient.OperandName)
			if err != nil {
				return true, nil, err
			}
			dep := obj.(*appsv1.Deployment)
			// Update the replicas
			dep.Spec.Replicas = &scale.Spec.Replicas
			// Update the deployment back in the tracker
			err = fakeKubeClient.Tracker().Update(gvr, dep, operatorclient.OperatorNamespace)
			if err != nil {
				return true, nil, err
			}
			return true, scale, nil
		}
		return false, nil, nil
	})

	operatorConfigClient := operatorconfigclientfake.NewSimpleClientset(deschedulerObjects...)
	operatorConfigInformers := operatorclientinformers.NewSharedInformerFactory(operatorConfigClient, 10*time.Minute)
	deschedulerClient := &operatorclient.DeschedulerClient{
		Ctx:            ctx,
		SharedInformer: operatorConfigInformers.Kubedeschedulers().V1().KubeDeschedulers().Informer(),
		OperatorClient: operatorConfigClient.KubedeschedulersV1(),
	}
	openshiftConfigClient := fakeconfigv1client.NewSimpleClientset(configObjects...)
	configInformers := configv1informers.NewSharedInformerFactory(openshiftConfigClient, 10*time.Minute)
	coreInformers := coreinformers.NewSharedInformerFactory(fakeKubeClient, 10*time.Minute)
	kubeInformersForNamespaces := v1helpers.NewKubeInformersForNamespaces(
		fakeKubeClient,
		"",
		operatorclient.OperatorNamespace,
	)
	scheme := runtime.NewScheme()

	targetConfigReconciler := NewTargetConfigReconciler(
		ctx,
		"RELATED_IMAGE_OPERAND_IMAGE",
		"RELATED_IMAGE_SOFTTAINTER_IMAGE",
		operatorConfigClient.KubedeschedulersV1(),
		operatorConfigInformers.Kubedeschedulers().V1().KubeDeschedulers(),
		deschedulerClient,
		fakeKubeClient,
		dynamicfake.NewSimpleDynamicClient(scheme),
		configInformers,
		coreInformers,
		kubeInformersForNamespaces,
		NewFakeRecorder(1024),
	)

	operatorConfigInformers.Start(ctx.Done())
	configInformers.Start(ctx.Done())
	coreInformers.Start(ctx.Done())
	kubeInformersForNamespaces.Start(ctx.Done())

	operatorConfigInformers.WaitForCacheSync(ctx.Done())
	configInformers.WaitForCacheSync(ctx.Done())
	coreInformers.WaitForCacheSync(ctx.Done())
	kubeInformersForNamespaces.WaitForCacheSync(ctx.Done())

	return targetConfigReconciler, operatorConfigClient
}

// buildKubeDeschedulerSpec creates a KubeDescheduler object with common fields required for validation.
// The apply function allows customizing the spec fields for specific test cases.
func buildKubeDeschedulerSpec(apply func(*deschedulerv1.KubeDeschedulerSpec)) *deschedulerv1.KubeDescheduler {
	descheduler := &deschedulerv1.KubeDescheduler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      operatorclient.OperatorConfigName,
			Namespace: operatorclient.OperatorNamespace,
		},
		Spec: deschedulerv1.KubeDeschedulerSpec{
			OperatorSpec: operatorv1.OperatorSpec{
				ManagementState: operatorv1.Managed,
			},
			Mode: deschedulerv1.Predictive,
		},
	}

	if apply != nil {
		apply(&descheduler.Spec)
	}

	return descheduler
}

// makeConfigMap creates a ConfigMap with the given asset path for testing.
func makeConfigMap(assetPath string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		Data:     map[string]string{"policy.yaml": string(bindata.MustAsset(assetPath))},
	}
}

// makeKubeVirtNodes creates two nodes with kubevirt.io/schedulable labels for testing.
func makeKubeVirtNodes() []runtime.Object {
	return []runtime.Object{
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node1",
				Labels: map[string]string{"kubevirt.io/schedulable": "true"},
			},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node2",
				Labels: map[string]string{"kubevirt.io/schedulable": "true"},
			},
		},
	}
}

// fakeSyncContext implements factory.SyncContext for testing
type fakeSyncContext struct {
	recorder events.Recorder
}

func (f *fakeSyncContext) Queue() workqueue.RateLimitingInterface {
	return nil
}

func (f *fakeSyncContext) QueueKey() string {
	return ""
}

func (f *fakeSyncContext) Recorder() events.Recorder {
	return f.recorder
}

func TestManageConfigMap(t *testing.T) {
	tempPSIPath, err := os.MkdirTemp("", "unittest")
	if err != nil {
		t.Fatalf("Failed test: %v", err)
	}
	defer func(tempPSIPath string) {
		err := os.RemoveAll(tempPSIPath)
		if err != nil {
			t.Fatalf("Failed test: %v", err)
		}
	}(tempPSIPath)

	tests := []struct {
		name            string
		schedulerConfig *configv1.Scheduler
		want            *corev1.ConfigMap
		descheduler     *deschedulerv1.KubeDescheduler
		nodes           []runtime.Object
		err             error
		forceDeployment bool
		missingPSI      bool
	}{
		{
			name: "DevKubeVirtRelieveAndMigrateWithoutCustomizations",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.DevKubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = nil
			}),
			want:  makeConfigMap("assets/relieveAndMigrateDefaults.yaml"),
			nodes: makeKubeVirtNodes(),
		},
		{
			name: "DevKubeVirtRelieveAndMigrateWithoutKubeVirt",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.DevKubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:          &deschedulerv1.LowDeviationThreshold,
					DevLowNodeUtilizationThresholds: &deschedulerv1.LowThreshold,
				}
			}),
			nodes: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node1",
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node2",
					},
				},
			},
			err:             fmt.Errorf("profile DevKubeVirtRelieveAndMigrate can only be used when KubeVirt is properly deployed"),
			forceDeployment: true,
		},
		{
			name: "DevKubeVirtRelieveAndMigrateWithoutPSI",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.DevKubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{DevLowNodeUtilizationThresholds: &deschedulerv1.LowThreshold}
			}),
			nodes:           makeKubeVirtNodes(),
			missingPSI:      true,
			err:             fmt.Errorf("profile DevKubeVirtRelieveAndMigrate can only be used when PSI metrics are enabled for the worker nodes"),
			forceDeployment: true,
		},
		{
			name:            "KubeVirtCompactAndScale with a LowNodeUtilization scheduler is rejected",
			schedulerConfig: configLowNodeUtilization,
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtCompactAndScale}
			}),
			nodes:           makeKubeVirtNodes(),
			err:             fmt.Errorf("enabling Descheduler KubeVirtCompactAndScale with Scheduler LowNodeUtilization may cause an eviction/scheduling hot loop"),
			forceDeployment: true,
		},
		{
			name:            "CompactAndScale with a LowNodeUtilization scheduler is rejected",
			schedulerConfig: configLowNodeUtilization,
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.CompactAndScale}
			}),
			err:             fmt.Errorf("enabling Descheduler CompactAndScale with Scheduler LowNodeUtilization may cause an eviction/scheduling hot loop"),
			forceDeployment: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateDeschedulerCR(tt.descheduler); err != nil {
				t.Fatalf("Test setup error: invalid descheduler configuration: %v", err)
			}
			if tt.schedulerConfig == nil {
				tt.schedulerConfig = configLowNodeUtilization
			}

			objects := []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "openshift-kube-scheduler",
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "kube-system",
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name:   operatorclient.OperatorNamespace,
						Labels: map[string]string{operatorclient.OpenshiftClusterMonitoringLabelKey: operatorclient.OpenshiftClusterMonitoringLabelValue},
					},
				},
			}
			objects = append(objects, tt.nodes...)

			ctx, cancelFunc := context.WithCancel(context.TODO())
			defer cancelFunc()

			testPSIPath := tempPSIPath
			if tt.missingPSI {
				testPSIPath = path.Join(tempPSIPath, "MISSING")
			}

			targetConfigReconciler, _ := initTargetConfigReconciler(ctx, objects, []runtime.Object{tt.schedulerConfig}, nil)
			targetConfigReconciler.psiPath = testPSIPath

			got, forceDeployment, err := targetConfigReconciler.manageConfigMap(tt.descheduler)
			if tt.err != nil {
				if err == nil {
					t.Fatalf("Expected error, not nil\n")
				}
				if tt.err.Error() != err.Error() {
					t.Fatalf("Expected error string: %v, got instead: %v\n", tt.err.Error(), err.Error())
				}
				if tt.forceDeployment != forceDeployment {
					t.Fatalf("Expected forceDeployment to be %v, got %v instead\n", tt.forceDeployment, forceDeployment)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v\n", err)
			}
			if !apiequality.Semantic.DeepEqual(tt.want.Data, got.Data) {
				t.Errorf("manageConfigMap diff \n\n %+v", cmp.Diff(tt.want.Data, got.Data))
			}
		})
	}
}

func TestManageDeployment(t *testing.T) {
	fakeRecorder := NewFakeRecorder(1024)
	tests := []struct {
		name                   string
		targetConfigReconciler *TargetConfigReconciler
		want                   *appsv1.Deployment
		descheduler            *deschedulerv1.KubeDescheduler
		checkContainerOnly     bool
		checkContainerArgsOnly bool
	}{
		{
			name: "NoFeatureGates",
			targetConfigReconciler: &TargetConfigReconciler{
				ctx:           context.TODO(),
				kubeClient:    fake.NewSimpleClientset(),
				eventRecorder: fakeRecorder,
				configSchedulerLister: &fakeSchedConfigLister{
					Items: map[string]*configv1.Scheduler{"cluster": configLowNodeUtilization},
				},
			},
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{"LifecycleAndUtilization"}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
				spec.Mode = deschedulerv1.Automatic
			}),
			checkContainerOnly: true,
			want: &appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:                     "openshift-descheduler",
									Image:                    "",
									TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
									SecurityContext: &corev1.SecurityContext{
										AllowPrivilegeEscalation: utilptr.To[bool](false),
										ReadOnlyRootFilesystem:   utilptr.To[bool](true),
										Capabilities: &corev1.Capabilities{
											Drop: []corev1.Capability{"ALL"},
										},
									},
									Resources: corev1.ResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceCPU:    resource.MustParse("100m"),
											corev1.ResourceMemory: resource.MustParse("500Mi"),
										},
									},
									Command: []string{"/bin/descheduler"},
									Args: []string{
										"--policy-config-file=/policy-dir/policy.yaml",
										"--logging-format=text",
										"--tls-cert-file=/certs-dir/tls.crt",
										"--tls-private-key-file=/certs-dir/tls.key",
										"--descheduling-interval=10s",
										"-v=2",
									},
									VolumeMounts: []corev1.VolumeMount{
										{
											Name:      "policy-volume",
											MountPath: "/policy-dir",
										},
										{
											Name:      "certs-dir",
											MountPath: "/certs-dir",
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "EvictionsInBackground",
			targetConfigReconciler: &TargetConfigReconciler{
				ctx:           context.TODO(),
				kubeClient:    fake.NewSimpleClientset(),
				eventRecorder: fakeRecorder,
				configSchedulerLister: &fakeSchedConfigLister{
					Items: map[string]*configv1.Scheduler{"cluster": configLowNodeUtilization},
				},
			},
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{"LifecycleAndUtilization"}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{DevEnableEvictionsInBackground: true}
				spec.Mode = deschedulerv1.Automatic
			}),
			checkContainerOnly:     true,
			checkContainerArgsOnly: true,
			want: &appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Args: []string{
										"--policy-config-file=/policy-dir/policy.yaml",
										"--logging-format=text",
										"--tls-cert-file=/certs-dir/tls.crt",
										"--tls-private-key-file=/certs-dir/tls.key",
										"--descheduling-interval=10s",
										"--feature-gates=EvictionsInBackground=true",
										"-v=2",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "DevKubeVirtRelieveAndMigrate enables EvictionsInBackground by default",
			targetConfigReconciler: &TargetConfigReconciler{
				ctx:           context.TODO(),
				kubeClient:    fake.NewSimpleClientset(),
				eventRecorder: fakeRecorder,
				configSchedulerLister: &fakeSchedConfigLister{
					Items: map[string]*configv1.Scheduler{"cluster": configLowNodeUtilization},
				},
			},
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.DevKubeVirtRelieveAndMigrate}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
				spec.Mode = deschedulerv1.Automatic
			}),
			checkContainerOnly:     true,
			checkContainerArgsOnly: true,
			want: &appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Args: []string{
										"--policy-config-file=/policy-dir/policy.yaml",
										"--logging-format=text",
										"--tls-cert-file=/certs-dir/tls.crt",
										"--tls-private-key-file=/certs-dir/tls.key",
										"--descheduling-interval=10s",
										"--feature-gates=EvictionsInBackground=true",
										"-v=2",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateDeschedulerCR(tt.descheduler); err != nil {
				t.Fatalf("Test setup error: invalid descheduler configuration: %v", err)
			}
			got, _, err := tt.targetConfigReconciler.manageDeschedulerDeployment(tt.descheduler, nil)
			if err != nil {
				t.Fatalf("Unexpected error: %v\n", err)
			}
			if tt.checkContainerOnly {
				if tt.checkContainerArgsOnly {
					if !apiequality.Semantic.DeepEqual(tt.want.Spec.Template.Spec.Containers[0].Args, got.Spec.Template.Spec.Containers[0].Args) {
						t.Errorf("manageDeployment diff \n\n %+v", cmp.Diff(tt.want.Spec.Template.Spec.Containers[0].Args, got.Spec.Template.Spec.Containers[0].Args))
					}
				} else {
					if !apiequality.Semantic.DeepEqual(tt.want.Spec.Template.Spec.Containers[0], got.Spec.Template.Spec.Containers[0]) {
						t.Errorf("manageDeployment diff \n\n %+v", cmp.Diff(tt.want.Spec.Template.Spec.Containers[0], got.Spec.Template.Spec.Containers[0]))
					}
				}
			} else {
				if !apiequality.Semantic.DeepEqual(tt.want, got) {
					t.Errorf("manageDeployment diff \n\n %+v", cmp.Diff(tt.want, got))
				}
			}
		})
	}
}

func TestManageSoftTainterDeployment(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.TODO())
	defer cancelFunc()

	tempPSIPath, err := os.MkdirTemp("", "unittest")
	if err != nil {
		t.Fatalf("Failed test: %v", err)
	}
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatalf("Failed test: %v", err)
		}
	}(tempPSIPath)

	expectedSoftTainterDeployment := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "softtainter",
			Namespace:       "openshift-kube-descheduler-operator",
			Annotations:     map[string]string{"operator.openshift.io/spec-hash": "ef97d3d0f3b5175d75facaefb8102ae00469a9d38676a3b6b4a96ef67b52b1b5"},
			Labels:          map[string]string{"app": "softtainer"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "operator.openshift.io/v1", Kind: "KubeDescheduler", Name: "cluster"}},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: utilptr.To(int32(1)),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "softtainer",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "softtainer"},
					Annotations: map[string]string{
						"kubectl.kubernetes.io/default-container": "openshift-softtainer",
						"openshift.io/required-scc":               "restricted-v2",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:    "openshift-softtainer",
							Command: []string{"/usr/bin/soft-tainter"},
							Args: []string{
								"--policy-config-file=/policy-dir/policy.yaml",
								"-v=2",
							},
							Image:                    "RELATED_IMAGE_SOFTTAINTER_IMAGE",
							TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
							LivenessProbe: &corev1.Probe{
								ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/livez", Port: intstr.FromInt32(6060), Scheme: corev1.URISchemeHTTP}},
								InitialDelaySeconds: 30,
								PeriodSeconds:       5,
								FailureThreshold:    1,
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromInt32(6060), Scheme: corev1.URISchemeHTTP}},
								InitialDelaySeconds: 5,
								PeriodSeconds:       5,
								FailureThreshold:    1,
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("500Mi"),
								},
							},
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: utilptr.To(false),
								Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
								ReadOnlyRootFilesystem:   utilptr.To(true),
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "policy-volume",
									MountPath: "/policy-dir",
								},
								{
									Name:      "certs-dir",
									MountPath: "/certs-dir",
								},
							},
						},
					},
					PriorityClassName: "system-cluster-critical",
					RestartPolicy:     corev1.RestartPolicyAlways,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: utilptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					ServiceAccountName: "openshift-descheduler-softtainter",
					Volumes: []corev1.Volume{
						{
							Name:         "policy-volume",
							VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cluster"}}},
						},
						{
							Name:         "certs-dir",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "kube-descheduler-serving-cert"}},
						},
					},
				},
			},
		},
	}
	tests := []struct {
		name                   string
		want                   *appsv1.Deployment
		descheduler            *deschedulerv1.KubeDescheduler
		objects                []runtime.Object
		checkContainerOnly     bool
		checkContainerArgsOnly bool
		psiAvailable           bool
		expectEnabled          bool
	}{
		{
			name: "KubeVirtRelieveAndMigrate",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node1",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
				},
			},
			checkContainerOnly:     false,
			checkContainerArgsOnly: false,
			psiAvailable:           true,
			expectEnabled:          true,
			want:                   expectedSoftTainterDeployment,
		},
		{
			name: "KubeVirtRelieveAndMigrate without PSI",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node1",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
				},
			},
			psiAvailable:  false,
			expectEnabled: false,
		},
		{
			name: "KubeVirtRelieveAndMigrate without KubeVirt",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			psiAvailable:  true,
			expectEnabled: false,
		},
		{
			name: "LifecycleAndUtilization (without the softtainer) and no leftovers on existing nodes",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.LifecycleAndUtilization}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node1",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: "extra1", Value: "extra1", Effect: corev1.TaintEffectNoSchedule},
						},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node2",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: "extra2", Value: "extra2", Effect: corev1.TaintEffectPreferNoSchedule},
						},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node3",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
				},
			},
			checkContainerOnly:     false,
			checkContainerArgsOnly: false,
			want:                   nil,
		},
		{
			name: "LifecycleAndUtilization (without the softtainer) but a leftover on existing nodes - 1",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.LifecycleAndUtilization}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node1",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node2",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintKey, Effect: corev1.TaintEffectPreferNoSchedule},
						},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node3",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
				},
			},
			checkContainerOnly:     false,
			checkContainerArgsOnly: false,
			expectEnabled:          true,
			want:                   expectedSoftTainterDeployment,
		},
		{
			name: "LifecycleAndUtilization (without the softtainer) but a leftover on existing nodes - 2",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.LifecycleAndUtilization}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects: []runtime.Object{
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node1",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: softtainter.OverUtilizedSoftTaintKey, Value: softtainter.OverUtilizedSoftTaintKey, Effect: corev1.TaintEffectPreferNoSchedule},
						},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node2",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintKey, Effect: corev1.TaintEffectPreferNoSchedule},
							{Key: softtainter.OverUtilizedSoftTaintKey, Value: softtainter.OverUtilizedSoftTaintKey, Effect: corev1.TaintEffectPreferNoSchedule},
						},
					},
				},
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "node3",
						Labels: map[string]string{"kubevirt.io/schedulable": "true"},
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: softtainter.AppropriatelyUtilizedSoftTaintKey, Value: softtainter.AppropriatelyUtilizedSoftTaintKey, Effect: corev1.TaintEffectPreferNoSchedule},
						},
					},
				},
			},
			checkContainerOnly:     false,
			checkContainerArgsOnly: false,
			expectEnabled:          true,
			want:                   expectedSoftTainterDeployment,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateDeschedulerCR(tt.descheduler); err != nil {
				t.Fatalf("Test setup error: invalid descheduler configuration: %v", err)
			}

			targetConfigReconciler, _ := initTargetConfigReconciler(ctx, tt.objects, nil, nil)
			if tt.psiAvailable {
				targetConfigReconciler.psiPath = tempPSIPath
			} else {
				targetConfigReconciler.psiPath = path.Join(tempPSIPath, "MISSING")
			}

			enabled, err := targetConfigReconciler.isSoftTainterNeeded(tt.descheduler)
			if err != nil {
				t.Fatalf("Unexpected error: %v\n", err)
			}
			if enabled != tt.expectEnabled {
				t.Fatalf("Expected isSoftTainterNeeded to return %v, got %v", tt.expectEnabled, enabled)
			}
			if tt.want == nil {
				return
			}
			got, _, err := targetConfigReconciler.manageSoftTainterDeployment(tt.descheduler, nil, enabled)
			if err != nil {
				t.Fatalf("Unexpected error: %v\n", err)
			}
			if tt.checkContainerOnly {
				if tt.checkContainerArgsOnly {
					if !apiequality.Semantic.DeepEqual(tt.want.Spec.Template.Spec.Containers[0].Args, got.Spec.Template.Spec.Containers[0].Args) {
						t.Errorf("manageSoftTainterDeployment diff \n\n %+v", cmp.Diff(tt.want.Spec.Template.Spec.Containers[0].Args, got.Spec.Template.Spec.Containers[0].Args))
					}
				} else {
					if !apiequality.Semantic.DeepEqual(tt.want.Spec.Template.Spec.Containers[0], got.Spec.Template.Spec.Containers[0]) {
						t.Errorf("manageSoftTainterDeployment diff \n\n %+v", cmp.Diff(tt.want.Spec.Template.Spec.Containers[0], got.Spec.Template.Spec.Containers[0]))
					}
				}
			} else {
				if !apiequality.Semantic.DeepEqual(tt.want, got) {
					t.Errorf("manageSoftTainterDeployment diff \n\n %+v", cmp.Diff(tt.want, got))
				}
			}
		})
	}
}

// TestSoftTainterPredicatesForCompaction pins the deployment gating for the
// KubeVirtCompactAndScale profile: the soft-tainter must be deployed, but the
// Prometheus-only resources (cluster-monitoring-view binding and the PSI alert)
// must not be.
func TestSoftTainterPredicatesForCompaction(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.TODO())
	defer cancelFunc()

	tempPSIPath, err := os.MkdirTemp("", "unittest")
	if err != nil {
		t.Fatalf("Failed test: %v", err)
	}
	defer func(path string) {
		if err := os.RemoveAll(path); err != nil {
			t.Fatalf("Failed test: %v", err)
		}
	}(tempPSIPath)

	tests := []struct {
		name                 string
		descheduler          *deschedulerv1.KubeDescheduler
		objects              []runtime.Object
		psiAvailable         bool
		expectSoftTainter    bool
		expectPrometheusNeed bool
	}{
		{
			name: "KubeVirtCompactAndScale with KubeVirt: soft-tainter yes, Prometheus no",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtCompactAndScale}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects:              makeKubeVirtNodes(),
			psiAvailable:         false, // compaction needs neither PSI nor Prometheus
			expectSoftTainter:    true,
			expectPrometheusNeed: false,
		},
		{
			name: "KubeVirtCompactAndScale without KubeVirt: no soft-tainter",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtCompactAndScale}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects:              nil,
			psiAvailable:         true,
			expectSoftTainter:    false,
			expectPrometheusNeed: false,
		},
		{
			name: "KubeVirtRelieveAndMigrate: both predicates agree",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.KubeVirtRelieveAndMigrate}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					DevDeviationThresholds:      &deschedulerv1.LowDeviationThreshold,
					DevActualUtilizationProfile: deschedulerv1.PrometheusCPUCombinedProfile,
				}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects:              makeKubeVirtNodes(),
			psiAvailable:         true,
			expectSoftTainter:    true,
			expectPrometheusNeed: true,
		},
		{
			name: "LifecycleAndUtilization with no leftovers: neither predicate",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.LifecycleAndUtilization}
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
			}),
			objects:              makeKubeVirtNodes(),
			psiAvailable:         true,
			expectSoftTainter:    false,
			expectPrometheusNeed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateDeschedulerCR(tt.descheduler); err != nil {
				t.Fatalf("Test setup error: invalid descheduler configuration: %v", err)
			}

			targetConfigReconciler, _ := initTargetConfigReconciler(ctx, tt.objects, nil, nil)
			if tt.psiAvailable {
				targetConfigReconciler.psiPath = tempPSIPath
			} else {
				targetConfigReconciler.psiPath = path.Join(tempPSIPath, "MISSING")
			}

			enabled, err := targetConfigReconciler.isSoftTainterNeeded(tt.descheduler)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if enabled != tt.expectSoftTainter {
				t.Errorf("isSoftTainterNeeded: expected %v, got %v", tt.expectSoftTainter, enabled)
			}

			promNeeded, err := targetConfigReconciler.isSoftTainterPrometheusNeeded(tt.descheduler)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if promNeeded != tt.expectPrometheusNeed {
				t.Errorf("isSoftTainterPrometheusNeeded: expected %v, got %v", tt.expectPrometheusNeed, promNeeded)
			}

			if tt.expectPrometheusNeed && !tt.expectSoftTainter {
				t.Errorf("inconsistent expectations: Prometheus cannot be needed when the soft-tainter is not deployed")
			}
		})
	}
}

func TestSync(t *testing.T) {
	fakeRecorder := NewFakeRecorder(1024)

	tests := []struct {
		name                   string
		targetConfigReconciler *TargetConfigReconciler
		descheduler            *deschedulerv1.KubeDescheduler
		err                    error
		condition              *operatorv1.OperatorCondition
	}{
		{
			name: "Invalid priority threshold configuration",
			targetConfigReconciler: &TargetConfigReconciler{
				ctx:           context.TODO(),
				kubeClient:    fake.NewSimpleClientset(),
				eventRecorder: fakeRecorder,
				configSchedulerLister: &fakeSchedConfigLister{
					Items: map[string]*configv1.Scheduler{"cluster": configLowNodeUtilization},
				},
			},
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{"LifecycleAndUtilization"}
				spec.ProfileCustomizations = &deschedulerv1.ProfileCustomizations{
					ThresholdPriority:          utilptr.To[int32](1000),
					ThresholdPriorityClassName: "className",
				}
			}),
			err: fmt.Errorf("It is invalid to set both .spec.profileCustomizations.thresholdPriority and .spec.profileCustomizations.ThresholdPriorityClassName fields"),
		},
		{
			name: "TargetConfigControllerDegraded kubevirt not deployed with DevKubeVirtRelieveAndMigrate profile",
			targetConfigReconciler: &TargetConfigReconciler{
				ctx:           context.TODO(),
				kubeClient:    fake.NewSimpleClientset(),
				eventRecorder: fakeRecorder,
				configSchedulerLister: &fakeSchedConfigLister{
					Items: map[string]*configv1.Scheduler{"cluster": configLowNodeUtilization},
				},
			},
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](10)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.DevKubeVirtRelieveAndMigrate}
			}),
			condition: &operatorv1.OperatorCondition{
				Type:   "TargetConfigControllerDegraded",
				Status: operatorv1.ConditionTrue,
				Reason: fmt.Sprintf("profile %v can only be used when KubeVirt is properly deployed", deschedulerv1.DevKubeVirtRelieveAndMigrate),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateDeschedulerCR(tt.descheduler); err != nil {
				t.Fatalf("Test setup error: invalid descheduler configuration: %v", err)
			}

			ctx := context.TODO()

			targetConfigReconciler, operatorClient := initTargetConfigReconciler(
				ctx,
				[]runtime.Object{
					&appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      operatorclient.OperandName,
							Namespace: operatorclient.OperatorNamespace,
						},
						Spec: appsv1.DeploymentSpec{
							Replicas: utilptr.To[int32](1),
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{},
							},
						},
					},
					&corev1.Namespace{
						ObjectMeta: metav1.ObjectMeta{
							Name:   operatorclient.OperatorNamespace,
							Labels: map[string]string{operatorclient.OpenshiftClusterMonitoringLabelKey: operatorclient.OpenshiftClusterMonitoringLabelValue},
						},
					},
				},
				[]runtime.Object{configLowNodeUtilization},
				[]runtime.Object{tt.descheduler},
			)

			err := targetConfigReconciler.sync()
			if tt.err != nil {
				if err == nil {
					t.Fatalf("Expected error, not nil\n")
				}
				if tt.err.Error() != err.Error() {
					t.Fatalf("Expected error string: %v, got instead: %v\n", tt.err.Error(), err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v\n", err)
			}
			if tt.condition != nil {
				kubeDeschedulerObj, err := operatorClient.KubedeschedulersV1().KubeDeschedulers(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperatorConfigName, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("Unable to get kubedescheduler object: %v", err)
				}
				found := false
				for _, condition := range kubeDeschedulerObj.Status.Conditions {
					if condition.Type == tt.condition.Type {
						found = true
						if condition.Status != tt.condition.Status {
							t.Fatalf("Expected %q condition status to be %v, got %v instead", condition.Type, tt.condition.Status, condition.Status)
						}
						if condition.Reason != tt.condition.Reason {
							t.Fatalf("Expected %q condition reason to be %q, got %q instead", condition.Type, tt.condition.Reason, condition.Reason)
						}
						break
					}
				}
				if !found {
					t.Fatalf("Unable to find %q condition in the kubedescheduler's status", tt.condition.Type)
				}
			}
		})
	}
}

// A scheduler configuration lister
type fakeSchedConfigLister struct {
	Err   error
	Items map[string]*configv1.Scheduler
}

func (lister *fakeSchedConfigLister) List(selector labels.Selector) ([]*configv1.Scheduler, error) {
	itemsList := make([]*configv1.Scheduler, 0)
	for _, v := range lister.Items {
		itemsList = append(itemsList, v)
	}
	return itemsList, lister.Err
}

func (lister *fakeSchedConfigLister) Get(name string) (*configv1.Scheduler, error) {
	if lister.Err != nil {
		return nil, lister.Err
	}
	item := lister.Items[name]
	if item == nil {
		return nil, errors.NewNotFound(schema.GroupResource{}, name)
	}
	return item, nil
}

// An events recorder
type fakeRecorder struct {
	Events chan string
}

func (f *fakeRecorder) Event(reason, note string) {
	if f.Events != nil {
		f.Events <- fmt.Sprintf("%s %s", reason, note)
	}
}

func (f *fakeRecorder) Eventf(reason, note string, args ...interface{}) {
	if f.Events != nil {
		msg := fmt.Sprintf("%s %s", reason, note)
		if len(args) > 0 {
			msg += " " + fmt.Sprint(args...)
		}
		f.Events <- msg
	}
}

func (f *fakeRecorder) Warning(reason, note string) {
	if f.Events != nil {
		f.Events <- fmt.Sprintf("%s %s", reason, note)
	}
}

func (f *fakeRecorder) Warningf(reason, note string, args ...interface{}) {
	if f.Events != nil {
		msg := fmt.Sprintf("%s %s", reason, note)
		if len(args) > 0 {
			msg += " " + fmt.Sprint(args...)
		}
		f.Events <- msg
	}
}

func (f *fakeRecorder) ForComponent(componentName string) events.Recorder {
	return *(*(events.Recorder))(unsafe.Pointer(f))
}

func (f *fakeRecorder) WithComponentSuffix(componentNameSuffix string) events.Recorder {
	return *(*(events.Recorder))(unsafe.Pointer(f))
}

func (f *fakeRecorder) WithContext(ctx context.Context) events.Recorder {
	return *(*(events.Recorder))(unsafe.Pointer(f))
}

func (f *fakeRecorder) ComponentName() string {
	return ""
}

func (f *fakeRecorder) Shutdown() {
}

func NewFakeRecorder(bufferSize int) *fakeRecorder {
	return &fakeRecorder{
		Events: make(chan string, bufferSize),
	}
}

func TestDeploymentScaling(t *testing.T) {
	tests := []struct {
		name             string
		descheduler      *deschedulerv1.KubeDescheduler
		nodes            []runtime.Object
		expectedReplicas int32
		expectError      bool
	}{
		{
			name: "Valid configuration should not scale down deployment",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](300)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.LifecycleAndUtilization}
			}),
			expectedReplicas: 1,
			expectError:      false,
		},
		{
			name: "Invalid CR with negative descheduling interval should scale down deployment",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](-10)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
			}),
			expectedReplicas: 0,
			expectError:      true,
		},
		{
			name: "Invalid CR with unset descheduling interval should scale down deployment",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = nil
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
			}),
			expectedReplicas: 0,
			expectError:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.expectError {
				if err := validateDeschedulerCR(tt.descheduler); err != nil {
					t.Fatalf("Test setup error: invalid descheduler configuration: %v", err)
				}
			}

			ctx := context.TODO()

			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      operatorclient.OperandName,
					Namespace: operatorclient.OperatorNamespace,
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: utilptr.To[int32](1),
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{},
					},
				},
			}

			objects := []runtime.Object{
				deployment,
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name:   operatorclient.OperatorNamespace,
						Labels: map[string]string{operatorclient.OpenshiftClusterMonitoringLabelKey: operatorclient.OpenshiftClusterMonitoringLabelValue},
					},
				},
			}
			objects = append(objects, tt.nodes...)

			targetConfigReconciler, _ := initTargetConfigReconciler(
				ctx,
				objects,
				[]runtime.Object{configLowNodeUtilization},
				[]runtime.Object{tt.descheduler},
			)

			err := targetConfigReconciler.sync()
			if tt.expectError {
				if err == nil {
					t.Fatalf("Expected error, but got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			}

			// Verify deployment replicas by getting it from the fake client
			deployment, err = targetConfigReconciler.kubeClient.AppsV1().Deployments(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperandName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get deployment: %v", err)
			}

			if deployment.Spec.Replicas == nil {
				t.Fatalf("Deployment replicas is nil")
			}

			if *deployment.Spec.Replicas != tt.expectedReplicas {
				t.Errorf("Expected deployment replicas to be %d, got %d", tt.expectedReplicas, *deployment.Spec.Replicas)
			}
		})
	}
}

func TestValidateDescheduler(t *testing.T) {
	tests := []struct {
		name        string
		descheduler *deschedulerv1.KubeDescheduler
		wantErr     bool
	}{
		{
			name: "Valid descheduler configuration",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](300)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
			}),
			wantErr: false,
		},
		{
			name: "Valid descheduler with multiple profiles",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](600)
				spec.Mode = deschedulerv1.Automatic
				spec.Profiles = []deschedulerv1.DeschedulerProfile{
					deschedulerv1.AffinityAndTaints,
					deschedulerv1.TopologyAndDuplicates,
				}
			}),
			wantErr: false,
		},
		{
			name: "Invalid descheduler with non-existing profile",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](300)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{"NonExistingProfile"}
			}),
			wantErr: true,
		},
		{
			name: "Descheduler with zero interval - rejected by schema validation",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](0)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
			}),
			wantErr: true,
		},
		{
			name: "Descheduler with negative interval - rejected by schema validation",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](-10)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
			}),
			wantErr: true,
		},
		{
			name: "Descheduler with positive interval",
			descheduler: buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
				spec.DeschedulingIntervalSeconds = utilptr.To[int32](100)
				spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
			}),
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDeschedulerCR(tt.descheduler)
			t.Log(err)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateDeschedulerCR() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func setupFakeClientsWithConfigObserver(t *testing.T, apiServer *configv1.APIServer) (*TargetConfigReconciler, operatorconfigclient.Interface, *configobservercontroller.ConfigObserver) {
	ctx := context.TODO()

	// Create KubeDescheduler CR
	kubeDescheduler := buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
		spec.DeschedulingIntervalSeconds = utilptr.To[int32](300)
		spec.Profiles = []deschedulerv1.DeschedulerProfile{deschedulerv1.AffinityAndTaints}
	})

	// Build list of objects to pre-populate the fake config client
	configObjects := []runtime.Object{configLowNodeUtilization}
	if apiServer != nil {
		configObjects = append(configObjects, apiServer)
	}

	// Setup required namespaces
	kubeClientObjects := []runtime.Object{
		&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: operatorclient.OperatorNamespace,
			},
		},
	}

	// Create fake clients
	fakeKubeClient := fake.NewSimpleClientset(kubeClientObjects...)
	operatorConfigClient := operatorconfigclientfake.NewSimpleClientset(kubeDescheduler)
	operatorConfigInformers := operatorclientinformers.NewSharedInformerFactory(operatorConfigClient, 10*time.Minute)

	// Add KubeDescheduler to informer cache before creating deschedulerClient
	operatorConfigInformers.Kubedeschedulers().V1().KubeDeschedulers().Informer().GetIndexer().Add(kubeDescheduler)

	deschedulerClient := &operatorclient.DeschedulerClient{
		Ctx:            ctx,
		SharedInformer: operatorConfigInformers.Kubedeschedulers().V1().KubeDeschedulers().Informer(),
		OperatorClient: operatorConfigClient.KubedeschedulersV1(),
	}
	openshiftConfigClient := fakeconfigv1client.NewSimpleClientset(configObjects...)
	configInformers := configv1informers.NewSharedInformerFactory(openshiftConfigClient, 10*time.Minute)

	// Populate required informer caches
	if apiServer != nil {
		configInformers.Config().V1().APIServers().Informer().GetIndexer().Add(apiServer)
	}

	kubeInformersForNamespaces := v1helpers.NewKubeInformersForNamespaces(
		fakeKubeClient,
		"",
		operatorclient.OperatorNamespace,
	)

	eventRecorder := events.NewInMemoryRecorder("", clock.RealClock{})

	// Create resource sync controller
	resourceSyncController, err := resourcesynccontroller.NewResourceSyncController(
		deschedulerClient,
		kubeInformersForNamespaces,
		fakeKubeClient,
		eventRecorder,
	)
	if err != nil {
		t.Fatalf("failed to create resource sync controller: %v", err)
	}

	// Create config observer - this registers event handlers with informers
	configObserver := configobservercontroller.NewConfigObserver(
		deschedulerClient,
		kubeInformersForNamespaces,
		configInformers,
		resourceSyncController,
		eventRecorder,
	)

	// Create target config reconciler - this registers event handlers with informers
	targetConfigReconciler := NewTargetConfigReconciler(
		ctx,
		"RELATED_IMAGE_OPERAND_IMAGE",
		"RELATED_IMAGE_SOFTTAINTER_IMAGE",
		operatorConfigClient.KubedeschedulersV1(),
		operatorConfigInformers.Kubedeschedulers().V1().KubeDeschedulers(),
		deschedulerClient,
		fakeKubeClient,
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		configInformers,
		coreinformers.NewSharedInformerFactory(fakeKubeClient, 10*time.Minute),
		kubeInformersForNamespaces,
		eventRecorder,
	)

	// Start informers after controllers have registered their event handlers
	operatorConfigInformers.Start(ctx.Done())
	configInformers.Start(ctx.Done())
	kubeInformersForNamespaces.Start(ctx.Done())

	operatorConfigInformers.WaitForCacheSync(ctx.Done())
	configInformers.WaitForCacheSync(ctx.Done())
	kubeInformersForNamespaces.WaitForCacheSync(ctx.Done())

	return targetConfigReconciler, operatorConfigClient, configObserver
}

func TestManageDeschedulerDeployment_TLSConfiguration(t *testing.T) {
	// Get the default Intermediate TLS profile
	intermediateProfile := configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
	intermediateCiphers := crypto.OpenSSLToIANACipherSuites(intermediateProfile.Ciphers)

	tests := []struct {
		name                 string
		apiServer            *configv1.APIServer
		expectedCipherSuites string
		expectedMinTLSVer    string
	}{
		{
			name:                 "no APIServer config",
			apiServer:            nil,
			expectedCipherSuites: fmt.Sprintf("--tls-cipher-suites=%s", strings.Join(intermediateCiphers, ",")),
			expectedMinTLSVer:    fmt.Sprintf("--tls-min-version=%s", intermediateProfile.MinTLSVersion),
		},
		{
			name: "APIServer with TLS security profile",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Spec: configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{
							TLSProfileSpec: configv1.TLSProfileSpec{
								Ciphers: []string{
									"ECDHE-ECDSA-AES128-GCM-SHA256",
									"ECDHE-RSA-AES128-GCM-SHA256",
								},
								MinTLSVersion: configv1.VersionTLS12,
							},
						},
					},
				},
			},
			expectedCipherSuites: "--tls-cipher-suites=TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			expectedMinTLSVer:    "--tls-min-version=VersionTLS12",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.TODO())
			defer cancel()

			// Setup fake clients with all required resources
			targetConfigReconciler, operatorConfigClient, configObserver := setupFakeClientsWithConfigObserver(t, tt.apiServer)

			// Verify ObservedConfig is empty before observer sync
			kubeDescheduler, err := operatorConfigClient.KubedeschedulersV1().KubeDeschedulers(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperatorConfigName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get kubedescheduler before observer sync: %v", err)
			}
			if len(kubeDescheduler.Spec.ObservedConfig.Raw) > 0 {
				t.Errorf("Expected ObservedConfig to be empty before observer sync, but got: %s", string(kubeDescheduler.Spec.ObservedConfig.Raw))
			}

			// Run config observer sync to populate ObservedConfig
			if err := configObserver.Sync(ctx, &fakeSyncContext{recorder: NewFakeRecorder(1024)}); err != nil {
				t.Fatalf("configObserver.Sync failed: %v", err)
			}

			// Verify ObservedConfig is populated after observer sync
			kubeDescheduler, err = operatorConfigClient.KubedeschedulersV1().KubeDeschedulers(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperatorConfigName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get kubedescheduler after observer sync: %v", err)
			}
			if len(kubeDescheduler.Spec.ObservedConfig.Raw) == 0 {
				t.Fatalf("Expected ObservedConfig to be populated after observer sync, but it was empty")
			}

			// Run target config reconciler sync
			if err := targetConfigReconciler.sync(); err != nil {
				t.Fatalf("targetConfigReconciler.sync failed: %v", err)
			}

			// Read the generated Deployment from the fake kube client
			actualDeployment, err := targetConfigReconciler.kubeClient.AppsV1().Deployments(operatorclient.OperatorNamespace).Get(ctx, operatorclient.OperandName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get deployment: %v", err)
			}

			// Check container args for TLS settings
			foundCipherSuites := false
			foundMinTLSVersion := false

			for _, arg := range actualDeployment.Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, "--tls-cipher-suites=") {
					foundCipherSuites = true
					if arg != tt.expectedCipherSuites {
						t.Errorf("Expected cipher suites arg %q, got %q", tt.expectedCipherSuites, arg)
					}
				}
				if strings.HasPrefix(arg, "--tls-min-version=") {
					foundMinTLSVersion = true
					if arg != tt.expectedMinTLSVer {
						t.Errorf("Expected min TLS version arg %q, got %q", tt.expectedMinTLSVer, arg)
					}
				}
			}

			if !foundCipherSuites {
				t.Errorf("Expected to find --tls-cipher-suites arg but didn't")
			}
			if !foundMinTLSVersion {
				t.Errorf("Expected to find --tls-min-version arg but didn't")
			}
		})
	}
}

func TestCheckProfileConflicts(t *testing.T) {
	// Helper function to create a KubeDescheduler with specified profiles
	makeKubeDeschedulerWithProfiles := func(profiles ...deschedulerv1.DeschedulerProfile) *deschedulerv1.KubeDescheduler {
		return buildKubeDeschedulerSpec(func(spec *deschedulerv1.KubeDeschedulerSpec) {
			spec.Profiles = profiles
			spec.DeschedulingIntervalSeconds = utilptr.To[int32](300)
		})
	}

	tests := []struct {
		name           string
		descheduler    *deschedulerv1.KubeDescheduler
		wantErr        bool
		expectedErrMsg string
	}{
		// Valid single profiles
		{
			name:        "Valid single profile: AffinityAndTaints",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.AffinityAndTaints),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: TopologyAndDuplicates",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.TopologyAndDuplicates),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: LifecycleAndUtilization",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.LifecycleAndUtilization),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: LongLifecycle",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.LongLifecycle),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: CompactAndScale",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: DevKubeVirtRelieveAndMigrate",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.DevKubeVirtRelieveAndMigrate),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: KubeVirtRelieveAndMigrate",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.KubeVirtRelieveAndMigrate),
			wantErr:     false,
		},
		{
			name:        "Valid single profile: KubeVirtCompactAndScale",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.KubeVirtCompactAndScale),
			wantErr:     false,
		},

		// Valid multiple profiles
		{
			name:        "Valid combination: AffinityAndTaints + TopologyAndDuplicates",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.AffinityAndTaints, deschedulerv1.TopologyAndDuplicates),
			wantErr:     false,
		},
		{
			name:        "Valid combination: AffinityAndTaints + LifecycleAndUtilization",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.AffinityAndTaints, deschedulerv1.LifecycleAndUtilization),
			wantErr:     false,
		},
		{
			name:        "Valid combination: AffinityAndTaints + EvictPodsWithPVC",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.AffinityAndTaints, deschedulerv1.EvictPodsWithPVC),
			wantErr:     false,
		},
		{
			name:        "Valid combination: LifecycleAndUtilization + EvictPodsWithLocalStorage",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.LifecycleAndUtilization, deschedulerv1.EvictPodsWithLocalStorage),
			wantErr:     false,
		},
		{
			name:        "Valid combination: LongLifecycle + TopologyAndDuplicates",
			descheduler: makeKubeDeschedulerWithProfiles(deschedulerv1.LongLifecycle, deschedulerv1.TopologyAndDuplicates),
			wantErr:     false,
		},

		// Duplicate profile detection
		{
			name:           "Duplicate profile: AffinityAndTaints twice",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.AffinityAndTaints, deschedulerv1.AffinityAndTaints),
			wantErr:        true,
			expectedErrMsg: "duplicate profiles are not allowed",
		},

		// Invalid profile combinations - 16 conflict pairs
		{
			name:           "Conflict: DevPreviewLongLifecycle and LifecycleAndUtilization",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.DevPreviewLongLifecycle, deschedulerv1.LifecycleAndUtilization),
			wantErr:        true,
			expectedErrMsg: "cannot declare DevPreviewLongLifecycle and LifecycleAndUtilization profiles simultaneously",
		},
		{
			name:           "Conflict: LongLifecycle and LifecycleAndUtilization",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.LongLifecycle, deschedulerv1.LifecycleAndUtilization),
			wantErr:        true,
			expectedErrMsg: "cannot declare LongLifecycle and LifecycleAndUtilization profiles simultaneously",
		},
		{
			name:           "Conflict: DevPreviewLongLifecycle and DevKubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.DevPreviewLongLifecycle, deschedulerv1.DevKubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare DevPreviewLongLifecycle and DevKubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: LongLifecycle and DevKubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.LongLifecycle, deschedulerv1.DevKubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare LongLifecycle and DevKubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: LifecycleAndUtilization and DevKubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.LifecycleAndUtilization, deschedulerv1.DevKubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare LifecycleAndUtilization and DevKubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: KubeVirtRelieveAndMigrate and DevKubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.KubeVirtRelieveAndMigrate, deschedulerv1.DevKubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare KubeVirtRelieveAndMigrate and DevKubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: DevPreviewLongLifecycle and KubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.DevPreviewLongLifecycle, deschedulerv1.KubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare DevPreviewLongLifecycle and KubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: LongLifecycle and KubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.LongLifecycle, deschedulerv1.KubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare LongLifecycle and KubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: LifecycleAndUtilization and KubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.LifecycleAndUtilization, deschedulerv1.KubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare LifecycleAndUtilization and KubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: SoftTopologyAndDuplicates and TopologyAndDuplicates",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.SoftTopologyAndDuplicates, deschedulerv1.TopologyAndDuplicates),
			wantErr:        true,
			expectedErrMsg: "cannot declare SoftTopologyAndDuplicates and TopologyAndDuplicates profiles simultaneously",
		},
		{
			name:           "Conflict: CompactAndScale and LifecycleAndUtilization",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale, deschedulerv1.LifecycleAndUtilization),
			wantErr:        true,
			expectedErrMsg: "cannot declare CompactAndScale and LifecycleAndUtilization profiles simultaneously",
		},
		{
			name:           "Conflict: CompactAndScale and LongLifecycle",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale, deschedulerv1.LongLifecycle),
			wantErr:        true,
			expectedErrMsg: "cannot declare CompactAndScale and LongLifecycle profiles simultaneously",
		},
		{
			name:           "Conflict: CompactAndScale and DevPreviewLongLifecycle",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale, deschedulerv1.DevPreviewLongLifecycle),
			wantErr:        true,
			expectedErrMsg: "cannot declare CompactAndScale and DevPreviewLongLifecycle profiles simultaneously",
		},
		{
			name:           "Conflict: CompactAndScale and DevKubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale, deschedulerv1.DevKubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare CompactAndScale and DevKubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: CompactAndScale and KubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale, deschedulerv1.KubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare CompactAndScale and KubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: CompactAndScale and TopologyAndDuplicates",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.CompactAndScale, deschedulerv1.TopologyAndDuplicates),
			wantErr:        true,
			expectedErrMsg: "cannot declare CompactAndScale and TopologyAndDuplicates profiles simultaneously",
		},
		{
			name:           "Conflict: KubeVirtCompactAndScale and KubeVirtRelieveAndMigrate",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.KubeVirtCompactAndScale, deschedulerv1.KubeVirtRelieveAndMigrate),
			wantErr:        true,
			expectedErrMsg: "cannot declare KubeVirtCompactAndScale and KubeVirtRelieveAndMigrate profiles simultaneously",
		},
		{
			name:           "Conflict: KubeVirtCompactAndScale and CompactAndScale",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.KubeVirtCompactAndScale, deschedulerv1.CompactAndScale),
			wantErr:        true,
			expectedErrMsg: "cannot declare KubeVirtCompactAndScale and CompactAndScale profiles simultaneously",
		},
		{
			name:           "Conflict: KubeVirtCompactAndScale and LifecycleAndUtilization",
			descheduler:    makeKubeDeschedulerWithProfiles(deschedulerv1.KubeVirtCompactAndScale, deschedulerv1.LifecycleAndUtilization),
			wantErr:        true,
			expectedErrMsg: "cannot declare KubeVirtCompactAndScale and LifecycleAndUtilization profiles simultaneously",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDeschedulerCR(tt.descheduler)
			t.Log(err)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateDeschedulerCR() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.expectedErrMsg != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedErrMsg) {
					t.Errorf("validateDeschedulerCR() error message = %v, expectedErrMsg to contain %v", err, tt.expectedErrMsg)
				}
			}
		})
	}
}

func TestManageOperandNetworkPolicyAllow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kubeClient := fake.NewSimpleClientset()
	eventRecorder := events.NewInMemoryRecorder("test", clock.RealClock{})

	descheduler := &deschedulerv1.KubeDescheduler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      operatorclient.OperatorConfigName,
			Namespace: operatorclient.OperatorNamespace,
			UID:       "test-uid",
		},
	}

	reconciler := &TargetConfigReconciler{
		ctx:           ctx,
		kubeClient:    kubeClient,
		eventRecorder: eventRecorder,
		cache:         resourceapply.NewResourceCache(),
	}

	policy, modified, err := reconciler.manageOperandNetworkPolicyAllow(descheduler)
	if err != nil {
		t.Fatalf("manageOperandNetworkPolicyAllow failed: %v", err)
	}

	if !modified {
		t.Error("Expected modified=true when creating policy")
	}

	if policy.GetName() != allowNetworkPolicyOperandName {
		t.Errorf("Expected policy name %q, got %q", allowNetworkPolicyOperandName, policy.GetName())
	}

	if policy.GetNamespace() != operatorclient.OperatorNamespace {
		t.Errorf("Expected policy namespace %q, got %q", operatorclient.OperatorNamespace, policy.GetNamespace())
	}

	if got := policy.Spec.PodSelector.MatchLabels["app"]; got != operatorclient.OperandName {
		t.Errorf("Expected podSelector app=%q, got %q", operatorclient.OperandName, got)
	}
}

func TestManageSoftTainterNetworkPolicyAllow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kubeClient := fake.NewSimpleClientset()
	eventRecorder := events.NewInMemoryRecorder("test", clock.RealClock{})

	descheduler := &deschedulerv1.KubeDescheduler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      operatorclient.OperatorConfigName,
			Namespace: operatorclient.OperatorNamespace,
			UID:       "test-uid",
		},
	}

	reconciler := &TargetConfigReconciler{
		ctx:           ctx,
		kubeClient:    kubeClient,
		eventRecorder: eventRecorder,
		cache:         resourceapply.NewResourceCache(),
	}

	policy, modified, err := reconciler.manageSoftTainterNetworkPolicyAllow(descheduler, true)
	if err != nil {
		t.Fatalf("manageSoftTainterNetworkPolicyAllow(enabled) failed: %v", err)
	}
	if !modified {
		t.Error("Expected modified=true when creating softtainter policy")
	}
	if policy.GetName() != allowNetworkPolicySoftTainterName {
		t.Errorf("Expected policy name %q, got %q", allowNetworkPolicySoftTainterName, policy.GetName())
	}
	if policy.GetNamespace() != operatorclient.OperatorNamespace {
		t.Errorf("Expected policy namespace %q, got %q", operatorclient.OperatorNamespace, policy.GetNamespace())
	}
	if got := policy.Spec.PodSelector.MatchLabels["app"]; got != softTainterAppLabel {
		t.Errorf("Expected podSelector app=%q, got %q", softTainterAppLabel, got)
	}

	_, _, err = reconciler.manageSoftTainterNetworkPolicyAllow(descheduler, false)
	if err != nil {
		t.Fatalf("manageSoftTainterNetworkPolicyAllow(disabled) failed: %v", err)
	}
	_, getErr := kubeClient.NetworkingV1().NetworkPolicies(operatorclient.OperatorNamespace).Get(ctx, allowNetworkPolicySoftTainterName, metav1.GetOptions{})
	if !errors.IsNotFound(getErr) {
		t.Fatalf("Expected softtainter NetworkPolicy to be deleted when disabled, got: %v", getErr)
	}
}

// TestSoftTainterClusterRoleAllowsPodReads guards a permission the node
// compactor depends on. The compactor lists the pods assigned to a node to
// decide whether that node can be sealed safely: pods with local storage cannot
// live-migrate and must not be stranded on a sealed node. Without read access to
// pods the soft-tainter cannot register its spec.nodeName cache index, so the
// controller fails to start on exactly the compaction clusters this feature
// targets. Compaction-only clusters do not get the cluster-monitoring-view
// binding, so this ClusterRole is the only grant available.
func TestSoftTainterClusterRoleAllowsPodReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kubeClient := fake.NewSimpleClientset()
	eventRecorder := events.NewInMemoryRecorder("test", clock.RealClock{})

	descheduler := &deschedulerv1.KubeDescheduler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      operatorclient.OperatorConfigName,
			Namespace: operatorclient.OperatorNamespace,
			UID:       "test-uid",
		},
	}

	reconciler := &TargetConfigReconciler{
		ctx:           ctx,
		kubeClient:    kubeClient,
		eventRecorder: eventRecorder,
		cache:         resourceapply.NewResourceCache(),
	}

	clusterRole, _, err := reconciler.manageSoftTainterClusterRole(descheduler, true)
	if err != nil {
		t.Fatalf("manageSoftTainterClusterRole failed: %v", err)
	}

	requiredVerbs := map[string]bool{"get": false, "watch": false, "list": false}
	found := false
	for _, rule := range clusterRole.Rules {
		if !sets.New(rule.APIGroups...).Has("") {
			continue
		}
		if !sets.New(rule.Resources...).Has("pods") {
			continue
		}
		found = true
		for _, verb := range rule.Verbs {
			if _, ok := requiredVerbs[verb]; ok {
				requiredVerbs[verb] = true
			}
		}
	}

	if !found {
		t.Fatalf("soft-tainter ClusterRole has no rule granting access to %q; the node compactor cannot list pods to assess drainability", "pods")
	}
	for verb, present := range requiredVerbs {
		if !present {
			t.Errorf("soft-tainter ClusterRole is missing verb %q on %q", verb, "pods")
		}
	}
}
