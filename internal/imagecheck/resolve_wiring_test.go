package imagecheck

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pullingFakeClient is a fake Docker ImageAPIClient whose inspect result can
// change after a pull, so the three-tier Docker resolution (local daemon ->
// registry -> authenticated pull) can be driven deterministically.
type pullingFakeClient struct {
	client.ImageAPIClient
	inspectErr    error
	afterPull     image.InspectResponse
	pulled        bool
	pullCalls     int
	pullOpts      client.ImagePullOptions
	inspectBefore image.InspectResponse
}

func (f *pullingFakeClient) ImageInspect(_ context.Context, _ string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if f.pulled {
		return client.ImageInspectResult{InspectResponse: f.afterPull}, nil
	}
	if f.inspectErr != nil {
		return client.ImageInspectResult{}, f.inspectErr
	}
	return client.ImageInspectResult{InspectResponse: f.inspectBefore}, nil
}

type successfulPull struct{ client.ImagePullResponse }

func (successfulPull) Close() error               { return nil }
func (successfulPull) Wait(context.Context) error { return nil }

func (f *pullingFakeClient) ImagePull(_ context.Context, _ string, opts client.ImagePullOptions) (client.ImagePullResponse, error) {
	f.pullCalls++
	f.pullOpts = opts
	f.pulled = true
	return successfulPull{}, nil
}

func TestNewResolver_WiresEveryEngine(t *testing.T) {
	r := NewResolver()
	for _, engine := range []models.AtomEngine{models.AtomEngineDocker, models.AtomEnginePodman, models.AtomEngineKubernetes} {
		assert.NotNil(t, r.byEngine[engine], "engine %s must have a DigestFunc wired by default", engine)
	}
}

func TestNewResolver_PodmanAndKubernetesResolveViaRegistry(t *testing.T) {
	// The engine-independent registry client is what Podman and Kubernetes
	// resolve through — no engine daemon involved. Drive it against the v2
	// emulator (bearer-protected) with credentials from the resolver's source.
	reg := newFakeRegistry(t)
	reg.auth = "bearer"
	r := NewResolver(WithCredentialSource(staticCredentials(reg.username, reg.password)))

	ref := reg.host() + "/private/app:1.0"
	for _, engine := range []models.AtomEngine{models.AtomEnginePodman, models.AtomEngineKubernetes} {
		got, err := r.Resolve(context.Background(), engine, ref, 0)
		require.NoError(t, err, engine)
		assert.Equal(t, testDigest, got, engine)
	}
	assert.True(t, reg.obs().tokenHadBasic, "credentials from the resolver's source must reach the token exchange")
}

func TestNewResolver_DefaultRegistryClientUsesResolverCredentials(t *testing.T) {
	// The default wiring (no WithRegistryClient) must consult SetCredentials
	// — including one installed AFTER construction, which is how the server
	// wires it (Default() may be built before the secret providers are).
	reg := newFakeRegistry(t)
	reg.auth = "basic"
	r := NewResolver()

	ref := reg.host() + "/private/app:1.0"
	_, err := r.Resolve(context.Background(), models.AtomEnginePodman, ref, 0)
	assert.ErrorIs(t, err, ErrDigestUnavailable, "before credentials are installed a basic-auth registry is unresolvable")

	r.SetCredentials(staticCredentials(reg.username, reg.password))
	got, err := r.Resolve(context.Background(), models.AtomEnginePodman, ref, 0)
	require.NoError(t, err)
	assert.Equal(t, testDigest, got)

	// The same source feeds the Kubernetes engine.
	got, err = r.Resolve(context.Background(), models.AtomEngineKubernetes, ref, 0)
	require.NoError(t, err)
	assert.Equal(t, testDigest, got)
}

func TestDockerResolve_PrefersLocalDaemon(t *testing.T) {
	cli := &pullingFakeClient{inspectBefore: image.InspectResponse{
		ID:          "sha256:b79606fb3afea5bd1609ed40b622142f1c98125abcfe89a76a661b0e8e343910",
		RepoDigests: []string{"registry.example.com/app@sha256:25bf8e1a2393f1108d37029b3df5593236c755742ec93465bbafa9b290bddcf6"},
	}}
	registryCalled := false
	registryResolve := func(_ context.Context, _ string) (string, error) {
		registryCalled = true
		return "sha256:7f1e5d050b1c1a32025ef438e239d8725a56c8889cfc3ca557249e1b2a4d8393", nil
	}

	got, err := dockerResolve(context.Background(), cli, registryResolve, noCredentials, "registry.example.com/app:1.0")
	require.NoError(t, err)
	assert.Equal(t, "sha256:25bf8e1a2393f1108d37029b3df5593236c755742ec93465bbafa9b290bddcf6", got, "an image present in the daemon resolves locally")
	assert.False(t, registryCalled, "no registry round-trip when the daemon has the image")
	assert.Equal(t, 0, cli.pullCalls, "no pull when the daemon has the image")
}

func TestDockerResolve_FallsBackToRegistryWithoutPulling(t *testing.T) {
	cli := &pullingFakeClient{inspectErr: errors.New("No such image: registry.example.com/app:1.0")}
	registryResolve := func(_ context.Context, ref string) (string, error) {
		assert.Equal(t, "registry.example.com/app:1.0", ref)
		return "sha256:7f1e5d050b1c1a32025ef438e239d8725a56c8889cfc3ca557249e1b2a4d8393", nil
	}

	got, err := dockerResolve(context.Background(), cli, registryResolve, noCredentials, "registry.example.com/app:1.0")
	require.NoError(t, err)
	assert.Equal(t, "sha256:7f1e5d050b1c1a32025ef438e239d8725a56c8889cfc3ca557249e1b2a4d8393", got, "an absent image resolves via the registry manifest")
	assert.Equal(t, 0, cli.pullCalls, "a registry HEAD must not pull the image")
}

func TestDockerResolve_FallsBackToAuthenticatedPull(t *testing.T) {
	cli := &pullingFakeClient{
		inspectErr: errors.New("No such image"),
		afterPull: image.InspectResponse{
			ID:          "sha256:b79606fb3afea5bd1609ed40b622142f1c98125abcfe89a76a661b0e8e343910",
			RepoDigests: []string{"registry.example.com/app@sha256:5ca8a34eac37884841c6925cc3ce17323a6ed90543d759706c97f2582af8fb03"},
		},
	}
	registryResolve := func(_ context.Context, _ string) (string, error) {
		return "", errors.New("registry does not serve manifest HEAD")
	}
	creds := staticCredentials("puller", "pull:pass")

	got, err := dockerResolve(context.Background(), cli, registryResolve, creds, "registry.example.com/app:1.0")
	require.NoError(t, err)
	assert.Equal(t, "sha256:5ca8a34eac37884841c6925cc3ce17323a6ed90543d759706c97f2582af8fb03", got)
	assert.Equal(t, 1, cli.pullCalls, "the pull is the last resort, tried exactly once")

	// The pull carried the operator's credentials as Docker RegistryAuth.
	require.NotEmpty(t, cli.pullOpts.RegistryAuth, "RegistryAuth must be set when credentials exist for the registry")
	raw, err := base64.URLEncoding.DecodeString(cli.pullOpts.RegistryAuth)
	require.NoError(t, err)
	var auth struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		ServerAddress string `json:"serveraddress"`
	}
	require.NoError(t, json.Unmarshal(raw, &auth))
	assert.Equal(t, "puller", auth.Username)
	assert.Equal(t, "pull:pass", auth.Password)
	assert.Equal(t, "registry.example.com", auth.ServerAddress)
}

func TestDockerResolve_AnonymousPullWhenNoCredentials(t *testing.T) {
	const pulledConfig = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	cli := &pullingFakeClient{
		inspectErr: errors.New("No such image"),
		afterPull:  image.InspectResponse{ID: pulledConfig},
	}
	registryResolve := func(_ context.Context, _ string) (string, error) {
		return "", errors.New("unreachable")
	}

	got, err := dockerResolve(context.Background(), cli, registryResolve, noCredentials, "app:1.0")
	require.NoError(t, err)
	assert.Equal(t, MarkImageIDDigest(pulledConfig), got)
	assert.Empty(t, cli.pullOpts.RegistryAuth, "no credentials -> anonymous pull, exactly the pre-existing behaviour")
}

func TestDockerResolve_LocalImageWithoutRepoDigestsMarksImageID(t *testing.T) {
	const configID = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	cli := &pullingFakeClient{inspectBefore: image.InspectResponse{
		ID:          configID,
		RepoDigests: nil,
	}}
	registryCalled := false
	registryResolve := func(_ context.Context, _ string) (string, error) {
		registryCalled = true
		return "sha256:7f1e5d050b1c1a32025ef438e239d8725a56c8889cfc3ca557249e1b2a4d8393", nil
	}

	got, err := dockerResolve(context.Background(), cli, registryResolve, noCredentials, "locally-built:dev")
	require.NoError(t, err)
	assert.Equal(t, MarkImageIDDigest(configID), got)
	assert.False(t, registryCalled, "a local image must not consult the registry")
	assert.Equal(t, 0, cli.pullCalls, "a local image must not be pulled")
	assert.Equal(t, configID, PinReference("locally-built:dev", got))
}

func TestDockerResolve_CredentialLookupErrorAbortsPull(t *testing.T) {
	cli := &pullingFakeClient{inspectErr: errors.New("No such image")}
	registryResolve := func(_ context.Context, _ string) (string, error) {
		return "", errors.New("unreachable")
	}
	creds := func(_ context.Context, _ string) (Credentials, bool, error) {
		return Credentials{}, false, errors.New("vault sealed")
	}

	_, err := dockerResolve(context.Background(), cli, registryResolve, creds, "registry.example.com/app:1.0")
	require.Error(t, err)
	assert.Equal(t, 0, cli.pullCalls, "a failing credential source must not degrade to an anonymous pull that would mask the misconfiguration")
}

func TestPodmanResolve_PrefersRegistry(t *testing.T) {
	const registryDigest = "sha256:7f1e5d050b1c1a32025ef438e239d8725a56c8889cfc3ca557249e1b2a4d8393"
	localCalled := false
	localInspect := func(_ context.Context, _ string) (*podmanImageInspect, error) {
		localCalled = true
		return &podmanImageInspect{ID: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}, nil
	}
	registryResolve := func(_ context.Context, ref string) (string, error) {
		assert.Equal(t, "registry.example.com/app:1.0", ref)
		return registryDigest, nil
	}

	got, err := podmanResolve(context.Background(), registryResolve, localInspect, "registry.example.com/app:1.0")
	require.NoError(t, err)
	assert.Equal(t, registryDigest, got)
	assert.False(t, localCalled, "registry-resolvable tags must not consult local Podman storage")
}

func TestPodmanResolve_FallsBackToLocalImageID(t *testing.T) {
	// Podman reports ImageData.ID as bare 64-hex without a sha256: prefix.
	// Locally built or `podman load`ed images fail registry lookup (404) and
	// must fall back to the local image ID marked with ImageIDPrefix so
	// PinReference addresses the local ID directly and caching stays active.
	const rawHexID = "b79606fb3afea5bd1609ed40b622142f1c98125abcfe89a76a661b0e8e343910"
	const fullID = "sha256:" + rawHexID
	registryResolve := func(_ context.Context, _ string) (string, error) {
		return "", errors.New("404 Not Found")
	}
	localInspect := func(_ context.Context, ref string) (*podmanImageInspect, error) {
		assert.Equal(t, "caesiumcloud/tf-runner:abc-amd64", ref)
		return &podmanImageInspect{ID: rawHexID}, nil
	}

	got, err := podmanResolve(context.Background(), registryResolve, localInspect, "caesiumcloud/tf-runner:abc-amd64")
	require.NoError(t, err)
	assert.Equal(t, MarkImageIDDigest(fullID), got)
	assert.Equal(t, fullID, PinReference("caesiumcloud/tf-runner:abc-amd64", got))

	// A prefixed sha256:<hex> ID is accepted identically.
	prefixedInspect := func(_ context.Context, _ string) (*podmanImageInspect, error) {
		return &podmanImageInspect{ID: fullID}, nil
	}
	gotPrefixed, err := podmanResolve(context.Background(), registryResolve, prefixedInspect, "caesiumcloud/tf-runner:abc-amd64")
	require.NoError(t, err)
	assert.Equal(t, MarkImageIDDigest(fullID), gotPrefixed)
}

func TestPodmanResolve_FailsWhenRegistryAndLocalInspectBothFail(t *testing.T) {
	registryResolve := func(_ context.Context, _ string) (string, error) {
		return "", errors.New("404 Not Found")
	}
	localInspect := func(_ context.Context, _ string) (*podmanImageInspect, error) {
		return nil, errors.New("image not known")
	}

	_, err := podmanResolve(context.Background(), registryResolve, localInspect, "caesiumcloud/missing:dev")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404 Not Found")
	assert.Contains(t, err.Error(), "image not known")
}

func TestPodmanHTTPInspect_UnixSocketWireContract(t *testing.T) {
	const rawHexID = "b79606fb3afea5bd1609ed40b622142f1c98125abcfe89a76a661b0e8e343910"
	sock := filepath.Join(t.TempDir(), "podman.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sock)
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	var seenPath string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"` + rawHexID + `","RepoDigests":[]}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	got, err := podmanResolve(
		context.Background(),
		func(context.Context, string) (string, error) { return "", errors.New("404 Not Found") },
		func(ctx context.Context, ref string) (*podmanImageInspect, error) {
			return podmanHTTPInspect(ctx, "unix://"+sock, ref)
		},
		"caesiumcloud/tf-runner:abc-amd64",
	)
	require.NoError(t, err)
	assert.Equal(t, "/images/caesiumcloud%2Ftf-runner:abc-amd64/json", seenPath)
	assert.Equal(t, MarkImageIDDigest("sha256:"+rawHexID), got)
	assert.Equal(t, "sha256:"+rawHexID, PinReference("caesiumcloud/tf-runner:abc-amd64", got))
}
