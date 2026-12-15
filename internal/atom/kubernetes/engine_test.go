package kubernetes

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caesium-cloud/caesium/internal/atom"
	"github.com/caesium-cloud/caesium/pkg/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

func (s *KubernetesTestSuite) TestNewEngine() {
	engine, err := NewEngine(
		context.Background(),
		fake.NewClientset().CoreV1(),
	)
	assert.NoError(s.T(), err)
	assert.NotNil(s.T(), engine)
}

// TestNewEngineNoConfigReturnsError proves the config-load failure path
// (no kubeconfig, no in-cluster config) returns a clean, actionable error
// instead of panicking — the root cause of #479 (caesium dev --once panicked
// with an unrecovered Go panic on an unreachable kubernetes engine).
func (s *KubernetesTestSuite) TestNewEngineNoConfigReturnsError() {
	orig := getKubernetesCore
	defer func() { getKubernetesCore = orig }()
	getKubernetesCore = func(string) (corev1.CoreV1Interface, error) {
		return nil, fmt.Errorf("no configuration has been provided")
	}

	engine, err := NewEngine(context.Background())
	assert.Nil(s.T(), engine)
	if assert.Error(s.T(), err) {
		assert.Contains(s.T(), err.Error(), "kubernetes engine unavailable")
		// Must name the setting this constructor actually reads
		// (CAESIUM_KUBERNETES_CONFIG) rather than the standard KUBECONFIG
		// env var, which clientcmd.BuildConfigFromFlags never consults here.
		assert.Contains(s.T(), err.Error(), "CAESIUM_KUBERNETES_CONFIG")
		assert.NotContains(s.T(), err.Error(), "KUBECONFIG",
			"KUBECONFIG has no effect on this code path and must not be recommended")
	}
}

func (s *KubernetesTestSuite) TestGet() {
	req := &atom.EngineGetRequest{
		ID: testAtomID,
	}

	s.backend.
		On("Get", testAtomID).
		Return()

	c, err := s.engine.Get(req)
	assert.Nil(s.T(), err)
	assert.Equal(s.T(), "default/"+req.ID, c.ID(), "a legacy unqualified id resolves in the default namespace and comes back qualified")
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestGetError() {
	req := &atom.EngineGetRequest{}

	s.backend.
		On("Get", "").
		Return(fmt.Errorf("invalid pod name"))

	c, err := s.engine.Get(req)
	assert.NotNil(s.T(), err)
	assert.Nil(s.T(), c)
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestList() {
	req := &atom.EngineListRequest{}

	s.backend.On("List").Return()

	c, err := s.engine.List(req)
	assert.Nil(s.T(), err)
	assert.NotNil(s.T(), c)
	assert.Len(s.T(), c, 1)
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestCreate() {
	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   testImage,
		Command: []string{"test", "cmd"},
	}

	s.backend.
		On("Create", mock.AnythingOfType("*v1.Pod")).
		Return()

	c, err := s.engine.Create(req)
	assert.Nil(s.T(), err)
	assert.NotNil(s.T(), c)
	assert.True(s.T(), strings.HasPrefix(c.ID(), "default/"+testAtomID), c.ID())
	s.backend.AssertExpectations(s.T())
}

// TestCreateUsesDigestPinnedImage locks the kubelet-facing half of pinDigests:
// PullIfNotPresent on a mutable tag would reuse whatever digest is already
// present locally. A digest-pinned Image is a different identity, so the
// kubelet pulls B even when tag A is warm.
func (s *KubernetesTestSuite) TestCreateUsesDigestPinnedImage() {
	const digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pinned := testImage + "@" + digest
	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   pinned,
		Command: []string{"test"},
	}

	podMatcher := mock.MatchedBy(func(pod *v1.Pod) bool {
		if len(pod.Spec.Containers) != 1 {
			return false
		}
		c := pod.Spec.Containers[0]
		return c.Image == pinned && c.ImagePullPolicy == v1.PullIfNotPresent
	})

	s.backend.
		On("Create", podMatcher).
		Return()

	_, err := s.engine.Create(req)
	s.Require().NoError(err)
	s.backend.AssertExpectations(s.T())
}

// The nix-snapshotter CRI image service resolves this reference on the node.
// The prefix and store path must reach the kubelet intact.
func (s *KubernetesTestSuite) TestCreatePreservesNixSnapshotterImage() {
	const image = "nix:0/nix/store/3n58xw4373jp0ljirf06d8077j15pc4j-hello.tar"
	s.backend.On("Create", mock.MatchedBy(func(pod *v1.Pod) bool {
		return len(pod.Spec.Containers) == 1 &&
			pod.Spec.Containers[0].Image == image &&
			pod.Spec.Containers[0].ImagePullPolicy == v1.PullIfNotPresent
	})).Return().Once()

	_, err := s.engine.Create(&atom.EngineCreateRequest{Name: testAtomID, Image: image})
	s.Require().NoError(err)
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestCreateAppliesSpec() {
	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   testImage,
		Command: []string{"test"},
		Spec: container.Spec{
			Env:     map[string]string{"FOO": "bar"},
			WorkDir: "/app",
			Mounts: []container.Mount{{
				Type:   container.MountTypeBind,
				Source: "/host",
				Target: "/data",
			}},
		},
	}

	podMatcher := mock.MatchedBy(func(pod *v1.Pod) bool {
		c := pod.Spec.Containers[0]
		if c.WorkingDir != "/app" || len(c.Env) != 1 || c.Env[0].Name != "FOO" || c.Env[0].Value != "bar" {
			return false
		}
		if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != "/data" {
			return false
		}
		if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].HostPath == nil || pod.Spec.Volumes[0].HostPath.Path != "/host" {
			return false
		}
		return true
	})

	s.backend.
		On("Create", podMatcher).
		Return()

	_, err := s.engine.Create(req)
	s.Require().NoError(err)
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestCreateAppliesResolvedVolumesAndIdentity() {
	automount := false
	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   testImage,
		Command: []string{"test"},
		Spec: container.Spec{
			Kubernetes: &container.KubernetesSpec{
				ServiceAccountName:           "caesium-deployer",
				PodAnnotations:               map[string]string{"iam": "enabled"},
				AutomountServiceAccountToken: &automount,
			},
			ResolvedVolumeMounts: []container.VolumeMount{
				{
					Name:     "work",
					Type:     container.VolumeMountTypePVC,
					Source:   "ci-shared-rwx",
					Target:   "/work",
					ReadOnly: true,
					SubPath:  "plans",
				},
				{
					Name:   "scratch",
					Type:   container.VolumeMountTypeClaimTemplate,
					Target: "/scratch",
					ClaimTemplate: &container.KubernetesClaimTemplate{
						StorageClass: "nfs-csi",
						Size:         "5Gi",
						AccessMode:   "ReadWriteOnce",
					},
				},
				{
					Name:   "nfs",
					Type:   container.VolumeMountTypeVolumeSource,
					Target: "/nfs",
					VolumeSource: map[string]any{
						"nfs": map[string]any{"server": "10.0.0.5", "path": "/export/caesium"},
					},
				},
			},
		},
	}

	podMatcher := mock.MatchedBy(func(pod *v1.Pod) bool {
		if pod.Spec.ServiceAccountName != "caesium-deployer" {
			return false
		}
		if pod.Annotations["iam"] != "enabled" {
			return false
		}
		if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
			return false
		}
		c := pod.Spec.Containers[0]
		if len(c.VolumeMounts) != 3 || c.VolumeMounts[0].MountPath != "/work" || !c.VolumeMounts[0].ReadOnly || c.VolumeMounts[0].SubPath != "plans" {
			return false
		}
		if len(pod.Spec.Volumes) != 3 {
			return false
		}
		if pod.Spec.Volumes[0].PersistentVolumeClaim == nil || pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "ci-shared-rwx" {
			return false
		}
		if pod.Spec.Volumes[1].Ephemeral == nil || pod.Spec.Volumes[1].Ephemeral.VolumeClaimTemplate == nil {
			return false
		}
		claim := pod.Spec.Volumes[1].Ephemeral.VolumeClaimTemplate.Spec
		if claim.StorageClassName == nil || *claim.StorageClassName != "nfs-csi" {
			return false
		}
		if len(claim.AccessModes) != 1 || claim.AccessModes[0] != v1.ReadWriteOnce {
			return false
		}
		if _, ok := claim.Resources.Requests[v1.ResourceStorage]; !ok {
			return false
		}
		return pod.Spec.Volumes[2].NFS != nil &&
			pod.Spec.Volumes[2].NFS.Server == "10.0.0.5" &&
			pod.Spec.Volumes[2].NFS.Path == "/export/caesium"
	})

	s.backend.
		On("Create", podMatcher).
		Return()

	_, err := s.engine.Create(req)
	s.Require().NoError(err)
	s.backend.AssertExpectations(s.T())
}

// TestCreateDelegatesToKueue asserts that a step declaring a Kueue queue stamps
// the kueue.x-k8s.io/queue-name label on the created pod (and preserves the
// Caesium management label). The label is all Caesium sets — Kueue's webhook
// gates the pod for admission, which is how scheduling is delegated rather than
// performed by Caesium.
func (s *KubernetesTestSuite) TestCreateDelegatesToKueue() {
	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   testImage,
		Command: []string{"test"},
		Spec: container.Spec{
			Kubernetes: &container.KubernetesSpec{
				QueueName: "data-eng",
			},
		},
	}

	podMatcher := mock.MatchedBy(func(pod *v1.Pod) bool {
		if pod.Labels[kueueQueueLabel] != "data-eng" {
			return false
		}
		// The Caesium management label must not be clobbered by the queue label.
		if _, ok := pod.Labels[atom.Label]; !ok {
			return false
		}
		return true
	})

	s.backend.
		On("Create", podMatcher).
		Return()

	_, err := s.engine.Create(req)
	s.Require().NoError(err)
	s.backend.AssertExpectations(s.T())
}

// TestCreateNoQueueOmitsKueueLabel asserts the queue label is absent when no
// queue is declared, so non-Kueue clusters are unaffected.
func (s *KubernetesTestSuite) TestCreateNoQueueOmitsKueueLabel() {
	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   testImage,
		Command: []string{"test"},
	}

	podMatcher := mock.MatchedBy(func(pod *v1.Pod) bool {
		_, hasQueue := pod.Labels[kueueQueueLabel]
		return !hasQueue
	})

	s.backend.
		On("Create", podMatcher).
		Return()

	_, err := s.engine.Create(req)
	s.Require().NoError(err)
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestCreateError() {
	req := &atom.EngineCreateRequest{
		Name:    "",
		Image:   testImage,
		Command: []string{"test", "cmd"},
	}

	s.backend.
		On("Create", mock.AnythingOfType("*v1.Pod")).
		Return(fmt.Errorf("invalid pod name"))

	c, err := s.engine.Create(req)
	assert.NotNil(s.T(), err)
	assert.Nil(s.T(), c)
	s.backend.AssertExpectations(s.T())
}

// TestCreateCancelledDuringCreateRequest covers a round-4 adversarial-review
// finding: even after the docker/podman orphan-cleanup fix, a SIGINT
// landing WHILE the pod-create API request itself is in flight could still
// orphan a pod — the API server may persist it before the client sees a
// cancellation error, and Create would return with no handle at all to
// clean up. The fake backend cancels the engine's context from inside its
// Create handler (simulating the server completing the request at the
// exact moment SIGINT arrives) and then reports success, proving Create
// still definitively completes the allocation call, notices the
// cancellation afterward, and deletes the pod it just learned the name of
// rather than leaking it. The pod's name isn't known ahead of time (a
// client-generated UUID suffix), so the Delete expectation is registered
// from inside the Create callback once the actual name is known.
func (s *KubernetesTestSuite) TestCreateCancelledDuringCreateRequest() {
	ctx, cancel := context.WithCancel(context.Background())
	backend := &mockKubernetesBackend{}
	engine := singleNamespaceEngine(ctx, backend)

	req := &atom.EngineCreateRequest{
		Name:    testAtomID,
		Image:   testImage,
		Command: []string{"test", "cmd"},
	}

	backend.
		On("Create", mock.AnythingOfType("*v1.Pod")).
		Run(func(args mock.Arguments) {
			pod := args.Get(0).(*v1.Pod)
			backend.On("Delete", pod.Name).Return()
			cancel()
		}).
		Return()

	c, err := engine.Create(req)
	assert.Nil(s.T(), c)
	assert.ErrorIs(s.T(), err, context.Canceled,
		"Create must report the cancellation, not a spurious success, once it notices the caller gave up")
	backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestCreateDeadlineDuringCreateRequest() {
	backend := &mockKubernetesBackend{}
	engine := singleNamespaceEngine(context.Background(), backend)
	req := &atom.EngineCreateRequest{Name: testAtomID, Image: testImage, Command: []string{"test"}}

	backend.On("Create", mock.AnythingOfType("*v1.Pod")).Run(func(args mock.Arguments) {
		pod := args.Get(0).(*v1.Pod)
		backend.On("Delete", pod.Name).Return(nil)
	}).Return(context.DeadlineExceeded)

	c, err := engine.Create(req)
	assert.Nil(s.T(), c)
	assert.ErrorIs(s.T(), err, context.DeadlineExceeded)
	backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestCreateAlreadyCancelledSkipsAPI() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	backend := &mockKubernetesBackend{}
	engine := singleNamespaceEngine(ctx, backend)

	pod, err := engine.Create(&atom.EngineCreateRequest{Name: testAtomID, Image: testImage})
	s.Nil(pod)
	s.ErrorIs(err, context.Canceled)
	backend.AssertNotCalled(s.T(), "Create", mock.Anything)
}

type delayedCreateDelete struct {
	name        string
	options     metav1.DeleteOptions
	hasDeadline bool
	err         error
}

type delayedCreateBackend struct {
	kubernetesBackend
	entered     chan string
	release     chan struct{}
	deletes     chan delayedCreateDelete
	createErr   error
	deleteCount atomic.Int32
	persisted   atomic.Bool
}

func (b *delayedCreateBackend) Create(_ context.Context, pod *v1.Pod, _ metav1.CreateOptions) (*v1.Pod, error) {
	b.entered <- pod.Name
	<-b.release
	if b.createErr != nil {
		return nil, b.createErr
	}
	return pod, nil
}

func (b *delayedCreateBackend) Delete(ctx context.Context, name string, options metav1.DeleteOptions) error {
	_, hasDeadline := ctx.Deadline()
	var err error
	if !b.persisted.Load() {
		err = apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name)
	} else {
		b.persisted.Store(false)
	}
	b.deleteCount.Add(1)
	b.deletes <- delayedCreateDelete{name: name, options: options, hasDeadline: hasDeadline, err: err}
	return err
}

// A Pod can be scheduled as soon as the API persists it, even when the
// response is held in flight. The deadline must start deletion before that
// response arrives. A second deletion after the response covers the opposite
// ordering, where the first deletion found no Pod yet.
func (s *KubernetesTestSuite) TestCreateDeadlineDeletesBeforeDelayedResponse() {
	for _, tc := range []struct {
		name        string
		createErr   error
		latePersist bool
	}{
		{name: "pod already persisted"},
		{
			name:        "pod persisted after early NotFound",
			latePersist: true,
		},
		{
			name:        "create response fails after early NotFound",
			createErr:   context.DeadlineExceeded,
			latePersist: true,
		},
	} {
		s.Run(tc.name, func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			backend := &delayedCreateBackend{
				entered:   make(chan string, 1),
				release:   make(chan struct{}),
				deletes:   make(chan delayedCreateDelete, 64),
				createErr: tc.createErr,
			}
			backend.persisted.Store(!tc.latePersist)
			defer func() {
				select {
				case <-backend.release:
				default:
					close(backend.release)
				}
			}()
			engine := singleNamespaceEngine(ctx, backend)
			result := make(chan error, 1)
			go func() {
				_, err := engine.Create(&atom.EngineCreateRequest{Name: testAtomID, Image: testImage})
				result <- err
			}()

			var podName string
			select {
			case podName = <-backend.entered:
			case <-time.After(5 * time.Second):
				s.T().Fatal("Create did not reach the API")
			}
			cancel()
			select {
			case deleted := <-backend.deletes:
				s.Equal(podName, deleted.name)
				s.True(deleted.hasDeadline, "cleanup API call must be bounded")
				s.Require().NotNil(deleted.options.GracePeriodSeconds)
				s.Equal(int64(1), *deleted.options.GracePeriodSeconds)
				if tc.latePersist {
					s.True(apierrors.IsNotFound(deleted.err))
				} else {
					s.NoError(deleted.err)
				}
			case <-time.After(5 * time.Second):
				s.T().Fatal("deadline did not delete the pod before Create returned")
			}
			if tc.latePersist {
				// The first delete saw no Pod. The API persists it now but
				// still withholds its Create response: retry must delete it
				// before the response is released.
				backend.persisted.Store(true)
				deadline := time.After(5 * time.Second)
				deletedLatePod := false
				for !deletedLatePod {
					select {
					case deleted := <-backend.deletes:
						s.Equal(podName, deleted.name)
						deletedLatePod = deleted.err == nil
					case <-deadline:
						s.T().Fatal("late Pod was not deleted while Create remained pending")
					}
				}
			}
			select {
			case <-result:
				s.T().Fatal("Create returned before the held API response was released")
			default:
			}
			close(backend.release)
			select {
			case deleted := <-backend.deletes:
				s.Equal(podName, deleted.name, "reconciliation must use the same unique Pod name")
			case <-time.After(5 * time.Second):
				s.T().Fatal("Create did not reconcile a possible late Pod")
			}
			select {
			case err := <-result:
				s.ErrorIs(err, context.Canceled)
			case <-time.After(5 * time.Second):
				s.T().Fatal("Create did not finish after the API response")
			}
			wantDeletes := int32(2)
			if tc.latePersist {
				wantDeletes++
			}
			s.GreaterOrEqual(backend.deleteCount.Load(), wantDeletes)
		})
	}
}

func (s *KubernetesTestSuite) TestStop() {
	req := &atom.EngineStopRequest{
		ID: testAtomID,
	}

	s.backend.
		On("Delete", testAtomID).
		Return()

	assert.Nil(s.T(), s.engine.Stop(req))
	backend := s.backend
	s.True(backend.lastDeleteHasDeadline, "the Kubernetes API call must be bounded even when callers request immediate container termination")
	s.Nil(backend.lastDeleteOptions.GracePeriodSeconds, "ordinary graceful stop retains the pod's configured grace period")
	s.Require().NotNil(backend.lastDeleteOptions.PropagationPolicy)
	s.Equal(metav1.DeletePropagationForeground, *backend.lastDeleteOptions.PropagationPolicy)
	backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestForceStopKeepsKubeletTerminationAcknowledgement() {
	backend := s.backend
	backend.On("Delete", testAtomID).Return()

	s.Require().NoError(s.engine.Stop(&atom.EngineStopRequest{ID: testAtomID, Force: true}))
	s.Require().NotNil(backend.lastDeleteOptions.GracePeriodSeconds)
	s.Equal(int64(1), *backend.lastDeleteOptions.GracePeriodSeconds,
		"a force stop must shorten grace without immediately erasing a potentially running pod from the API")
	s.Require().NotNil(backend.lastDeleteOptions.PropagationPolicy)
	s.Equal(metav1.DeletePropagationBackground, *backend.lastDeleteOptions.PropagationPolicy)
	s.True(backend.lastDeleteHasDeadline)
	backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestStopError() {
	req := &atom.EngineStopRequest{
		ID: "",
	}

	s.backend.
		On("Delete", "").
		Return(fmt.Errorf("invalid pod name"))

	assert.NotNil(s.T(), s.engine.Stop(req))
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestStopTimeout() {
	req := &atom.EngineStopRequest{
		ID:      testAtomID,
		Timeout: time.Nanosecond,
		Force:   true,
	}

	s.backend.
		On("Delete", testAtomID).
		Return()

	assert.NotNil(s.T(), s.engine.Stop(req))
	backend := s.backend
	s.Require().NotNil(backend.lastDeleteOptions.GracePeriodSeconds)
	s.Equal(int64(1), *backend.lastDeleteOptions.GracePeriodSeconds)
	s.Require().NotNil(backend.lastDeleteOptions.PropagationPolicy)
	s.Equal(metav1.DeletePropagationBackground, *backend.lastDeleteOptions.PropagationPolicy)
	s.True(backend.lastDeleteHasDeadline, "cleanup must be bounded independently of the expired task context")
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestLogs() {
	req := &atom.EngineLogsRequest{
		ID:    testAtomID,
		Since: time.Now(),
	}

	s.backend.
		On("GetLogs", testAtomID).
		Return()

	logs, err := s.engine.Logs(req)
	assert.Nil(s.T(), err)
	assert.NotNil(s.T(), logs)

	buf, err := io.ReadAll(logs)
	assert.Nil(s.T(), err)
	assert.Equal(s.T(), "logs", string(buf))
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestLogsError() {
	req := &atom.EngineLogsRequest{ID: ""}

	s.backend.
		On("GetLogs", "").
		Return()

	logs, err := s.engine.Logs(req)
	assert.NotNil(s.T(), err)
	assert.Nil(s.T(), logs)
	s.backend.AssertExpectations(s.T())
}

func (s *KubernetesTestSuite) TestConvertKubernetesMountsLongAtomNameProducesUniqueDNSLabels() {
	// Production atom names are `<taskID>-<runID>` (73 chars) or
	// `<taskID>-<runID>-<instanceID>` (110 chars) — longer than Kubernetes's
	// 63-char DNS-1123 volume-name limit.
	longBase := "11111111-1111-1111-1111-111111111111-22222222-2222-2222-2222-222222222222-33333333-3333-3333-3333-333333333333"
	dns1123Label := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

	mounts := []container.Mount{
		{Type: container.MountTypeBind, Source: "/host/a", Target: "/a"},
		{Type: container.MountTypeBind, Source: "/host/b", Target: "/b", ReadOnly: true},
	}
	resolved := []container.VolumeMount{
		{Name: "src", Type: container.VolumeMountTypePVC, Source: "pvc-src", Target: "/src", ReadOnly: true},
		{Name: "tfstate_network", Type: container.VolumeMountTypePVC, Source: "pvc-state", Target: "/state"},
		{Name: strings.Repeat("verylongvolumename", 5), Type: container.VolumeMountTypePVC, Source: "pvc-cache", Target: "/cache", ReadOnly: true},
	}

	volMounts, vols, err := convertKubernetesMounts(longBase, mounts, resolved)
	s.Require().NoError(err)
	s.Require().Len(volMounts, 5)
	s.Require().Len(vols, 5)

	seen := map[string]struct{}{}
	for i, v := range vols {
		s.Require().LessOrEqual(len(v.Name), maxKubernetesVolumeNameLen, "volume %d name too long: %q", i, v.Name)
		s.Require().Regexp(dns1123Label, v.Name, "volume %d name must be a valid DNS-1123 label", i)
		_, dup := seen[v.Name]
		s.Require().Falsef(dup, "duplicate volume name %q", v.Name)
		seen[v.Name] = struct{}{}
		s.Equal(v.Name, volMounts[i].Name)
	}
}

func (s *KubernetesTestSuite) TestConvertKubernetesMountsDeduplicatesSharedPVC() {
	longBase := "11111111-1111-1111-1111-111111111111-22222222-2222-2222-2222-222222222222"

	// Mixed readOnly + readWrite mounts against the same PVC must share one
	// pod-level PersistentVolumeClaim volume with ReadOnly=false while keeping
	// per-mount ReadOnly and SubPath intact.
	volMounts, vols, err := convertKubernetesMounts(longBase, nil, []container.VolumeMount{
		{Name: "fixture", Type: container.VolumeMountTypePVC, Source: "caesium-integration-infra-rwx", Target: "/fixture", ReadOnly: true, SubPath: "run1/repo"},
		{Name: "src", Type: container.VolumeMountTypePVC, Source: "caesium-integration-infra-rwx", Target: "/src", ReadOnly: false, SubPath: "run1/workspace/src"},
		{Name: "tfcache", Type: container.VolumeMountTypePVC, Source: "caesium-integration-infra-rwx", Target: "/cache", ReadOnly: true, SubPath: "run1/workspace/cache"},
	})
	s.Require().NoError(err)
	s.Require().Len(vols, 1)
	s.Require().NotNil(vols[0].PersistentVolumeClaim)
	s.Equal("caesium-integration-infra-rwx", vols[0].PersistentVolumeClaim.ClaimName)
	s.False(vols[0].PersistentVolumeClaim.ReadOnly, "PVC volume must stay writable when any mount is read-write")
	s.Require().Len(volMounts, 3)
	for _, vm := range volMounts {
		s.Equal(vols[0].Name, vm.Name)
	}
	s.True(volMounts[0].ReadOnly)
	s.Equal("run1/repo", volMounts[0].SubPath)
	s.False(volMounts[1].ReadOnly)
	s.Equal("run1/workspace/src", volMounts[1].SubPath)
	s.True(volMounts[2].ReadOnly)
	s.Equal("run1/workspace/cache", volMounts[2].SubPath)

	// When every mount referencing the shared PVC is read-only, the pod-level
	// PVC volume stays ReadOnly=true.
	roMounts, roVols, err := convertKubernetesMounts(longBase, nil, []container.VolumeMount{
		{Name: "src", Type: container.VolumeMountTypePVC, Source: "caesium-integration-infra-rwx", Target: "/src", ReadOnly: true, SubPath: "run1/workspace/src"},
		{Name: "tfcache", Type: container.VolumeMountTypePVC, Source: "caesium-integration-infra-rwx", Target: "/cache", ReadOnly: true, SubPath: "run1/workspace/cache"},
	})
	s.Require().NoError(err)
	s.Require().Len(roVols, 1)
	s.True(roVols[0].PersistentVolumeClaim.ReadOnly)
	s.Require().Len(roMounts, 2)
	s.Equal(roVols[0].Name, roMounts[0].Name)
	s.Equal(roVols[0].Name, roMounts[1].Name)
}
