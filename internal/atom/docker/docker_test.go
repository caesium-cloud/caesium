package docker

import (
	"context"
	"io"
	"testing"
	"time"

	dockercontainer "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

var (
	testAtomID        = "test_id"
	testContainerName = "test_atom"
	testImage         = "caesiumcloud/caesium"
)

type DockerTestSuite struct {
	suite.Suite
	engine *dockerEngine
}

type mockDockerBackend struct {
	mock.Mock
}

func (m *mockDockerBackend) ContainerInspect(ctx context.Context, containerID string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	args := m.Called(containerID)
	if containerID == "" {
		return client.ContainerInspectResult{}, args.Error(0)
	}

	return client.ContainerInspectResult{Container: newContainer(containerID, &dockercontainer.State{})}, nil
}

func (m *mockDockerBackend) ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error) {
	args := m.Called(options)
	return args.Get(0).(client.ContainerListResult), args.Error(1)
}

func (m *mockDockerBackend) ContainerCreate(ctx context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	args := m.Called(opts.Config, opts.HostConfig, opts.Name)
	if len(args) > 0 && args.Error(0) != nil {
		return client.ContainerCreateResult{}, args.Error(0)
	}

	switch opts.Name {
	case "fail":
		return client.ContainerCreateResult{}, args.Error(0)
	case "":
		return client.ContainerCreateResult{ID: ""}, nil
	default:
		return client.ContainerCreateResult{ID: testAtomID}, nil
	}
}

func (m *mockDockerBackend) ContainerStart(ctx context.Context, container string, options client.ContainerStartOptions) (client.ContainerStartResult, error) {
	args := m.Called(container)
	if container == "" {
		return client.ContainerStartResult{}, args.Error(0)
	}
	return client.ContainerStartResult{}, nil
}

func (m *mockDockerBackend) ContainerWait(ctx context.Context, container string, _ client.ContainerWaitOptions) client.ContainerWaitResult {
	resultC := make(chan dockercontainer.WaitResponse, 1)
	errC := make(chan error, 1)
	args := m.Called(container)
	if container == "" {
		errC <- args.Error(0)
		close(errC)
		return client.ContainerWaitResult{Result: resultC, Error: errC}
	}
	resultC <- dockercontainer.WaitResponse{}
	close(resultC)
	close(errC)
	return client.ContainerWaitResult{Result: resultC, Error: errC}
}

func (m *mockDockerBackend) ContainerStop(ctx context.Context, container string, options client.ContainerStopOptions) (client.ContainerStopResult, error) {
	args := m.Called(container)
	if container == "" {
		return client.ContainerStopResult{}, args.Error(0)
	}
	return client.ContainerStopResult{}, nil
}

func (m *mockDockerBackend) ContainerRemove(ctx context.Context, container string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	args := m.Called(container)
	if container == "" {
		return client.ContainerRemoveResult{}, args.Error(0)
	}
	return client.ContainerRemoveResult{}, nil
}

func (m *mockDockerBackend) ContainerLogs(ctx context.Context, containerID string, options client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	args := m.Called(containerID)
	if containerID == "" {
		return nil, args.Error(0)
	}
	return args.Get(0).(io.ReadCloser), args.Error(1)
}

func (m *mockDockerBackend) ImageInspect(ctx context.Context, imageRef string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	args := m.Called(imageRef)
	if v, ok := args.Get(0).(image.InspectResponse); ok {
		return client.ImageInspectResult{InspectResponse: v}, args.Error(1)
	}
	return client.ImageInspectResult{}, args.Error(0)
}

func (m *mockDockerBackend) ClientVersion() string {
	args := m.Called()
	if len(args) > 0 {
		if v, ok := args.Get(0).(string); ok {
			return v
		}
	}
	return ""
}

type successfulPull struct{ client.ImagePullResponse }

func (successfulPull) Close() error               { return nil }
func (successfulPull) Wait(context.Context) error { return nil }

func (m *mockDockerBackend) ImagePull(ctx context.Context, imageRef string, options client.ImagePullOptions) (client.ImagePullResponse, error) {
	args := m.Called(imageRef)
	var err error
	if len(args) > 0 {
		err = args.Error(0)
	}
	if err != nil || imageRef == "" {
		return nil, err
	}
	return successfulPull{}, nil
}

func newContainer(id string, state *dockercontainer.State) dockercontainer.InspectResponse {
	return dockercontainer.InspectResponse{

		ID:      id,
		State:   state,
		Created: time.Now().Format(time.RFC3339Nano),
	}
}

func (s *DockerTestSuite) SetupTest() {
	s.engine = &dockerEngine{
		backend:            &mockDockerBackend{},
		ctx:                context.Background(),
		subpathHelperImage: subPathHelperImage,
	}
}

func TestDockerTestSuite(t *testing.T) {
	suite.Run(t, new(DockerTestSuite))
}

func (m *mockDockerBackend) ContainerStats(ctx context.Context, id string, _ client.ContainerStatsOptions) (client.ContainerStatsResult, error) {
	args := m.Called(id)
	return args.Get(0).(client.ContainerStatsResult), args.Error(1)
}
