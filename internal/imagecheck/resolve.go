package imagecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/docker/docker/api/types/image"
	dockerregistry "github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"
)

// ErrDigestUnavailable is returned when a digest cannot be resolved for an
// image — the registry is unreachable, rejects the configured credentials, the
// tag does not exist, or the engine has no DigestFunc wired. Callers treat this
// as unavailable immutable identity: when pinning is requested, callers must
// bypass result-cache reuse/publication and propagate uncertainty downstream.
var ErrDigestUnavailable = errors.New("imagecheck: image digest unavailable")

// DigestFunc resolves a single image reference to its content digest
// (sha256:...). Implementations may perform network I/O (a registry manifest
// HEAD, an engine inspect or pull); the Resolver wraps them with a short-TTL
// cache so steady-state runs pay the cost at most once per TTL window.
type DigestFunc func(ctx context.Context, imageRef string) (string, error)

type cachedDigest struct {
	// digest is the resolved sha256:... value, or "" for a negative entry
	// (resolution failed/unavailable). Negative entries are cached with a
	// shorter TTL so a transiently unreachable registry is retried promptly
	// without being hammered on every check.
	digest    string
	expiresAt time.Time
}

// negativeTTL bounds how long a failed resolution is remembered, given the
// caller's positive TTL. It is capped well below the positive TTL so a registry
// blip or a freshly pushed tag is re-checked soon, while still absorbing a
// burst of lookups for the same image. A zero (or negative) positive TTL means
// "always re-resolve", so the negative window is zero too.
func negativeTTL(ttl time.Duration) time.Duration {
	const cap = time.Minute
	if ttl <= 0 {
		return 0
	}
	if ttl < cap {
		return ttl
	}
	return cap
}

// Resolver resolves image tags to content digests and caches the mapping with a
// short, per-call TTL. It is safe for concurrent use. Resolution is
// engine-aware: each supported engine supplies a DigestFunc; engines without
// one (or with a nil func) report ErrDigestUnavailable so the caller falls back
// to execution without cache reuse when pinning was requested.
//
// The TTL is supplied per Resolve call (not fixed on the Resolver) so different
// jobs can demand different freshness against the same warm cache — e.g. a job
// with digestTTL: 0 re-resolves every check (immediate moved-tag detection)
// while others reuse the steady-state default and pay no registry round-trip.
type Resolver struct {
	now      func() time.Time
	mu       sync.Mutex
	entries  map[string]cachedDigest
	byEngine map[models.AtomEngine]DigestFunc
	registry *RegistryClient
	// credentials is the operator-configured registry credential source. It
	// is settable after construction (SetCredentials) because the process-wide
	// Default() resolver may be built before the secret providers are, and it
	// is read on every lookup so a later SetCredentials takes effect.
	credentials atomic.Pointer[CredentialFunc]
}

// ResolverOption configures a Resolver.
type ResolverOption func(*Resolver)

var (
	defaultResolver     *Resolver
	defaultResolverOnce sync.Once
)

// Default returns a process-wide shared Resolver, built lazily on first call.
// Sharing one instance means the tag->digest cache is warm across runs, so
// steady-state execution pays no per-task registry round-trip. The cache TTL is
// supplied per Resolve call, so the shared instance can serve jobs with
// different freshness requirements.
func Default() *Resolver {
	defaultResolverOnce.Do(func() {
		defaultResolver = NewResolver()
	})
	return defaultResolver
}

// WithEngineDigestFunc registers (or overrides) the DigestFunc for an engine.
// Primarily a test seam; production wiring uses NewResolver's defaults. A nil
// fn unwires the engine (Resolve reports ErrDigestUnavailable for it).
func WithEngineDigestFunc(engine models.AtomEngine, fn DigestFunc) ResolverOption {
	return func(r *Resolver) { r.byEngine[engine] = fn }
}

// WithClock overrides the clock used for TTL expiry (test seam).
func WithClock(now func() time.Time) ResolverOption {
	return func(r *Resolver) {
		if now != nil {
			r.now = now
		}
	}
}

// WithRegistryClient overrides the engine-independent registry client used for
// Podman/Kubernetes resolution and as Docker's fallback (test seam).
func WithRegistryClient(rc *RegistryClient) ResolverOption {
	return func(r *Resolver) {
		if rc != nil {
			r.registry = rc
		}
	}
}

// WithCredentialSource sets the registry credential source at construction
// time; SetCredentials does the same on a live Resolver.
func WithCredentialSource(fn CredentialFunc) ResolverOption {
	return func(r *Resolver) { r.SetCredentials(fn) }
}

// NewResolver builds a Resolver with a DigestFunc wired for every engine:
//
//   - Docker resolves via the local Docker daemon first (inspecting the image
//     for its RepoDigest / config digest — no network I/O when the image is
//     already present, the steady-state case). When the image is absent it
//     asks the registry directly (a manifest HEAD, no layers pulled) and, only
//     if that fails too, pulls the image with the configured registry
//     credentials and inspects it.
//   - Podman asks the engine-independent registry client first (so moved tags
//     on a registry are always detected) and falls back to inspecting the local
//     Podman daemon (`CAESIUM_PODMAN_URI`) when registry resolution fails, so
//     locally built or `podman load`ed images resolve to their content-addressed
//     image ID instead of bypassing result caching.
//   - Kubernetes resolves through the engine-independent registry client: the
//     kubelet resolves digests in the pod's pull status only after the pod
//     exists, so the server asks the registry itself.
//
// Registry credentials come from SetCredentials / WithCredentialSource
// (CredentialsFromSecrets over CAESIUM_REGISTRY_AUTH in the server). Without a
// credential source every registry is probed anonymously, so a private image
// that is not already present locally still falls back to the literal tag —
// which requires callers to bypass result-cache reuse. The cache TTL is
// supplied per Resolve call.
func NewResolver(opts ...ResolverOption) *Resolver {
	r := &Resolver{
		now:      time.Now,
		entries:  make(map[string]cachedDigest),
		byEngine: make(map[models.AtomEngine]DigestFunc),
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.registry == nil {
		r.registry = NewRegistryClient(WithCredentials(r.lookupCredentials))
	}
	defaults := map[models.AtomEngine]DigestFunc{
		models.AtomEngineDocker:     r.dockerDigest,
		models.AtomEnginePodman:     r.podmanDigest,
		models.AtomEngineKubernetes: r.registry.ResolveDigest,
	}
	for engine, fn := range defaults {
		if _, overridden := r.byEngine[engine]; !overridden {
			r.byEngine[engine] = fn
		}
	}
	return r
}

// SetCredentials installs (or replaces) the registry credential source. A nil
// fn reverts to anonymous probing. Safe to call concurrently with Resolve.
func (r *Resolver) SetCredentials(fn CredentialFunc) {
	if fn == nil {
		r.credentials.Store(nil)
		return
	}
	r.credentials.Store(&fn)
}

// lookupCredentials is the CredentialFunc handed to the registry client and
// the Docker pull path; it dereferences whatever SetCredentials last stored.
func (r *Resolver) lookupCredentials(ctx context.Context, registry string) (Credentials, bool, error) {
	fn := r.credentials.Load()
	if fn == nil {
		return Credentials{}, false, nil
	}
	return (*fn)(ctx, registry)
}

// Resolve returns the content digest (sha256:...) for the image run by the
// given engine. On any resolution failure it returns ErrDigestUnavailable (the
// underlying cause is logged), so callers can bypass result-cache reuse without
// special-casing every engine.
//
// ttl bounds how long a resolved tag->digest mapping is reused. It is a perf
// cache: within the window a moved tag is NOT re-detected (the prior digest is
// served). A ttl of 0 (or negative) disables the cache for this call — the
// digest is re-resolved every time, so a moved tag is detected immediately at
// the cost of a registry round-trip per check. Different callers may pass
// different TTLs against the same shared, warm cache.
func (r *Resolver) Resolve(ctx context.Context, engine models.AtomEngine, imageRef string, ttl time.Duration) (string, error) {
	imageRef = strings.TrimSpace(imageRef)
	if imageRef == "" {
		return "", ErrDigestUnavailable
	}

	// If the reference is already digest-pinned (foo@sha256:...), trust it
	// verbatim — no network round-trip, and the user has already opted into
	// immutability.
	if digest, ok := digestFromReference(imageRef); ok {
		return digest, nil
	}

	key := string(engine) + "|" + imageRef

	// ttl <= 0 means "always re-resolve": skip the positive-cache read so a
	// moved tag is detected on the very next check. (Resolved values are also
	// not stored below, so the cache cannot mask a later move either.)
	if ttl > 0 {
		r.mu.Lock()
		if entry, ok := r.entries[key]; ok && r.now().Before(entry.expiresAt) {
			digest := entry.digest
			r.mu.Unlock()
			// A cached entry with an empty digest is a remembered failure: fall
			// back to the tag without re-hitting the backend (negative caching).
			if digest == "" {
				return "", ErrDigestUnavailable
			}
			return digest, nil
		}
		r.mu.Unlock()
	}

	fn := r.byEngine[engine]
	if fn == nil {
		// No backend for this engine is a stable condition, so cache it
		// negatively to avoid re-evaluating on every check.
		r.cacheNegative(key, ttl)
		return "", ErrDigestUnavailable
	}

	digest, err := fn(ctx, imageRef)
	if err != nil {
		log.Warn("image digest resolution failed; immutable identity unavailable",
			"engine", engine, "image", imageRef, "error", err)
		r.cacheNegative(key, ttl)
		return "", ErrDigestUnavailable
	}
	digest = strings.TrimSpace(digest)
	canonical, ok := canonicalResolvedDigest(digest)
	if !ok {
		log.Warn("image digest resolution returned an invalid sha256 digest; immutable identity unavailable",
			"engine", engine, "image", imageRef, "digest", digest)
		r.cacheNegative(key, ttl)
		return "", ErrDigestUnavailable
	}
	digest = canonical

	if ttl > 0 {
		r.mu.Lock()
		r.entries[key] = cachedDigest{digest: digest, expiresAt: r.now().Add(ttl)}
		r.mu.Unlock()
	}

	return digest, nil
}

// cacheNegative remembers a failed/unavailable resolution for a bounded window
// so an unreachable registry (or an unsupported engine) is not re-probed and
// the logs are not flooded on every task check. With ttl <= 0 the failure is
// not cached (the caller opted into always re-resolving).
func (r *Resolver) cacheNegative(key string, ttl time.Duration) {
	negTTL := negativeTTL(ttl)
	if negTTL <= 0 {
		return
	}
	r.mu.Lock()
	r.entries[key] = cachedDigest{digest: "", expiresAt: r.now().Add(negTTL)}
	r.mu.Unlock()
}

var (
	dockerCli     *client.Client
	dockerCliOnce sync.Once
	dockerCliErr  error
)

// getDockerClient returns a process-wide shared Docker client, created lazily.
// The Docker client is thread-safe and intended to be long-lived, so a single
// instance is reused across all digest resolutions rather than re-dialed (and
// re-FD'd) per call. It is intentionally never Closed — it lives for the
// process.
func getDockerClient() (*client.Client, error) {
	dockerCliOnce.Do(func() {
		dockerCli, dockerCliErr = client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	})
	return dockerCli, dockerCliErr
}

// dockerDigest is the Docker engine's DigestFunc: the local daemon, then the
// registry, then an authenticated pull (see dockerResolve).
func (r *Resolver) dockerDigest(ctx context.Context, imageRef string) (string, error) {
	cli, err := getDockerClient()
	if err != nil {
		return "", fmt.Errorf("docker client: %w", err)
	}
	return dockerResolve(ctx, cli, r.registry.ResolveDigest, r.lookupCredentials, imageRef)
}

const (
	podmanInspectTimeout      = 10 * time.Second
	podmanInspectMaxBodyBytes = 1 << 20
)

type podmanImageInspect struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"`
}

type podmanImageInspector func(ctx context.Context, imageRef string) (*podmanImageInspect, error)

// podmanDigest is the Podman engine's DigestFunc: the registry first, then the
// local Podman daemon for locally built or loaded images (see podmanResolve).
func (r *Resolver) podmanDigest(ctx context.Context, imageRef string) (string, error) {
	return podmanResolve(ctx, r.registry.ResolveDigest, podmanLocalInspect, imageRef)
}

func podmanLocalInspect(ctx context.Context, imageRef string) (*podmanImageInspect, error) {
	uri := strings.TrimSpace(env.Variables().PodmanURI)
	if uri == "" {
		return nil, fmt.Errorf("podman URI not configured")
	}
	return podmanHTTPInspect(ctx, uri, imageRef)
}

// podmanHTTPInspect queries Podman's unversioned compat image-inspect endpoint
// (`GET /images/{name}/json`) directly over unix:// or http(s):// so
// internal/imagecheck stays free of Podman's heavy CGO/libgpgme bindings.
func podmanHTTPInspect(ctx context.Context, podmanURI, imageRef string) (*podmanImageInspect, error) {
	parsed, err := url.Parse(podmanURI)
	if err != nil {
		return nil, fmt.Errorf("podman URI %q: %w", podmanURI, err)
	}

	inspectCtx, cancel := context.WithTimeout(ctx, podmanInspectTimeout)
	defer cancel()

	var (
		transport *http.Transport
		baseURL   string
	)
	switch parsed.Scheme {
	case "unix":
		sockPath := parsed.Path
		if sockPath == "" {
			return nil, fmt.Errorf("podman unix URI %q has empty path", podmanURI)
		}
		transport = &http.Transport{
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", sockPath)
			},
		}
		baseURL = "http://d"
	case "http", "https":
		transport = &http.Transport{}
		baseURL = strings.TrimRight(podmanURI, "/")
	case "tcp":
		transport = &http.Transport{}
		baseURL = "http://" + strings.TrimRight(parsed.Host+parsed.Path, "/")
	default:
		return nil, fmt.Errorf("unsupported podman URI scheme %q", parsed.Scheme)
	}
	defer transport.CloseIdleConnections()

	endpoint := baseURL + "/images/" + url.PathEscape(imageRef) + "/json"
	req, err := http.NewRequestWithContext(inspectCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("podman inspect request: %w", err)
	}

	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("podman inspect %s: %w", imageRef, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, podmanInspectMaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("podman inspect %s: read body: %w", imageRef, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("podman inspect %s: status %d: %s", imageRef, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var info podmanImageInspect
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("podman inspect %s: decode response: %w", imageRef, err)
	}
	return &info, nil
}

// podmanResolve resolves a digest for the Podman engine in two tiers:
//
//  1. Ask the registry for the manifest digest (a HEAD; no layers move) with
//     the configured credentials. Registry-backed tags always get the
//     registry's current manifest digest so moved tags are detected even when
//     an older copy sits in local Podman storage.
//  2. When the registry cannot resolve the reference (e.g. a locally built or
//     `podman load`ed image that was never pushed, or an unreachable registry),
//     inspect the local Podman daemon. Local images return their normalized
//     config ID marked with ImageIDPrefix (`id:sha256:...`), so PinReference
//     addresses the exact image ID in Podman's local storage without attempting
//     a registry pull.
func podmanResolve(ctx context.Context, registryResolve DigestFunc, localInspect podmanImageInspector, imageRef string) (string, error) {
	var registryErr error
	if registryResolve != nil {
		digest, err := registryResolve(ctx, imageRef)
		if err == nil && digest != "" {
			return digest, nil
		}
		registryErr = err
	}

	if localInspect != nil {
		digest, inspectErr := podmanInspectDigest(ctx, localInspect, imageRef)
		if inspectErr == nil && digest != "" {
			return digest, nil
		}
		if registryErr != nil {
			return "", fmt.Errorf("%w (local podman inspect: %v)", registryErr, inspectErr)
		}
		if inspectErr != nil {
			return "", inspectErr
		}
	}

	if registryErr != nil {
		return "", registryErr
	}
	return "", ErrDigestUnavailable
}

// podmanInspectDigest extracts a content-addressed digest from a local Podman
// image inspect response. Because it runs only after registry resolution fails
// (a locally built/loaded image or offline daemon), it prefers the normalized
// local image ID marked with ImageIDPrefix (`id:sha256:...`) so PinReference
// addresses the exact local image ID (`sha256:...`) without relying on a
// registry pull or short-name RepoDigests lookup.
func podmanInspectDigest(ctx context.Context, inspectFn podmanImageInspector, imageRef string) (string, error) {
	info, err := inspectFn(ctx, imageRef)
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", fmt.Errorf("podman: empty inspect response for %s", imageRef)
	}
	if id, ok := normalizeLocalImageID(info.ID); ok {
		return MarkImageIDDigest(id), nil
	}
	if digest := repoDigest(imageRef, info.RepoDigests); digest != "" {
		return digest, nil
	}
	return "", fmt.Errorf("podman: no digest for %s", imageRef)
}

// normalizeLocalImageID converts a daemon image ID (either `sha256:<64-hex>`
// as Docker returns or bare `<64-hex>` as Podman returns) into canonical
// `sha256:<64-hex>` form.
func normalizeLocalImageID(raw string) (string, bool) {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return "", false
	}
	if !strings.HasPrefix(raw, "sha256:") {
		raw = "sha256:" + raw
	}
	if !digestPattern.MatchString(raw) {
		return "", false
	}
	return raw, true
}

// dockerResolve resolves a digest for the Docker engine in three tiers:
//
//  1. Inspect the image in the local daemon. Present images (the common case)
//     resolve with no network I/O at all.
//  2. Ask the registry for the manifest digest (a HEAD; no layers move). This
//     is the engine-independent path Podman/Kubernetes use, with the same
//     credentials.
//  3. Pull the image with the configured registry credentials and inspect it
//     again — the pre-existing behaviour, kept as the last resort so a registry
//     that cannot serve manifest HEADs (or is reachable only by the daemon)
//     still resolves.
func dockerResolve(ctx context.Context, cli client.ImageAPIClient, registryResolve DigestFunc, creds CredentialFunc, imageRef string) (string, error) {
	digest, inspectErr := dockerInspectDigest(ctx, cli, imageRef)
	if inspectErr == nil && digest != "" {
		return digest, nil
	}

	if registryResolve != nil {
		digest, registryErr := registryResolve(ctx, imageRef)
		if registryErr == nil && digest != "" {
			return digest, nil
		}
		log.Debug("docker: image not present locally and registry lookup failed; pulling to resolve digest",
			"image", imageRef, "registry_error", registryErr)
	}

	// Not present (or no usable digest yet): pull, then inspect again.
	if pullErr := dockerPull(ctx, cli, imageRef, creds); pullErr != nil {
		// The pull error is the actionable one (auth, unreachable registry,
		// credential lookup); keep the inspect error as context.
		if inspectErr != nil {
			return "", fmt.Errorf("%w (not present locally: %v)", pullErr, inspectErr)
		}
		return "", pullErr
	}

	digest, err := dockerInspectDigest(ctx, cli, imageRef)
	if err != nil {
		return "", err
	}
	if digest == "" {
		return "", fmt.Errorf("docker: no digest for %s after pull", imageRef)
	}
	return digest, nil
}

// dockerInspectDigest returns a content-addressed digest for an image. It
// prefers a RepoDigest (the registry manifest digest, stable across hosts), and
// falls back to the image's own config digest (inspect.ID) when there are no
// RepoDigests — which is the case for locally built or never-pushed images.
// Config IDs are returned with ImageIDPrefix so PinReference executes them as
// image IDs instead of name@digest pins the classic Docker reference store
// cannot resolve.
func dockerInspectDigest(ctx context.Context, cli client.ImageAPIClient, imageRef string) (string, error) {
	inspect, err := cli.ImageInspect(ctx, imageRef)
	if err != nil {
		return "", err
	}
	if digest := repoDigest(imageRef, inspect.RepoDigests); digest != "" {
		return digest, nil
	}
	// A config digest is content-addressed and valid as a cache key, but it is
	// not a repository digest: PinReference must execute it as the image ID.
	if digestPattern.MatchString(inspect.ID) {
		return MarkImageIDDigest(inspect.ID), nil
	}
	return "", nil
}

// canonicalResolvedDigest accepts a repository digest (sha256:...) or a local
// image-ID digest (id:sha256:...). Anything else is rejected so callers fall
// back to the tag.
func canonicalResolvedDigest(digest string) (string, bool) {
	digest = strings.TrimSpace(digest)
	if rest, ok := strings.CutPrefix(digest, ImageIDPrefix); ok {
		if !digestPattern.MatchString(rest) {
			return "", false
		}
		return MarkImageIDDigest(rest), true
	}
	if !digestPattern.MatchString(digest) {
		return "", false
	}
	return digest, true
}

// dockerPull pulls imageRef through the daemon, sending the operator-configured
// registry credentials (if any for the image's registry) as RegistryAuth.
func dockerPull(ctx context.Context, cli client.ImageAPIClient, imageRef string, creds CredentialFunc) error {
	opts := image.PullOptions{}
	registryAuth, err := dockerRegistryAuth(ctx, creds, imageRef)
	if err != nil {
		return err
	}
	opts.RegistryAuth = registryAuth

	r, err := cli.ImagePull(ctx, imageRef, opts)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	// Drain the pull progress stream so the pull completes before we re-inspect.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return nil
}

// dockerRegistryAuth builds the base64 RegistryAuth value the Docker API
// expects for imageRef's registry, or "" when no credentials are configured
// for it (anonymous pull, the pre-existing behaviour).
func dockerRegistryAuth(ctx context.Context, creds CredentialFunc, imageRef string) (string, error) {
	if creds == nil {
		return "", nil
	}
	ref, err := ParseReference(imageRef)
	if err != nil {
		return "", err
	}
	c, ok, err := creds(ctx, ref.Registry)
	if err != nil {
		return "", fmt.Errorf("registry %s: credentials: %w", ref.Registry, err)
	}
	if !ok {
		return "", nil
	}
	encoded, err := dockerregistry.EncodeAuthConfig(dockerregistry.AuthConfig{
		Username:      c.Username,
		Password:      c.Password,
		ServerAddress: ref.Registry,
	})
	if err != nil {
		return "", fmt.Errorf("registry %s: encode auth: %w", ref.Registry, err)
	}
	return encoded, nil
}

// repoDigest picks the sha256 digest from a list of RepoDigests entries (each
// of the form "repo@sha256:..."). When several entries are present it prefers
// the one whose repository matches the requested image, falling back to the
// first parseable digest.
func repoDigest(imageRef string, repoDigests []string) string {
	if len(repoDigests) == 0 {
		return ""
	}
	wantRepo := repositoryOf(imageRef)
	var fallback string
	for _, rd := range repoDigests {
		digest, ok := digestFromReference(rd)
		if !ok {
			continue
		}
		if fallback == "" {
			fallback = digest
		}
		if wantRepo != "" && strings.HasPrefix(rd, wantRepo+"@") {
			return digest
		}
	}
	return fallback
}

// digestFromReference extracts the sha256:... component from a reference of the
// form "name@sha256:...". Returns false when the reference carries no digest.
func digestFromReference(ref string) (string, bool) {
	at := strings.LastIndex(ref, "@")
	if at < 0 {
		return "", false
	}
	digest := ref[at+1:]
	if !digestPattern.MatchString(digest) {
		return "", false
	}
	return digest, true
}

// repositoryOf strips the tag/digest from an image reference, leaving the
// repository (registry/name) so RepoDigests entries can be matched. It is
// digest-aware: it only treats a trailing ":tag" as a tag when it appears after
// the last "/" (so registry ports like "host:5000/img" are not mistaken for a
// tag).
func repositoryOf(imageRef string) string {
	if at := strings.LastIndex(imageRef, "@"); at >= 0 {
		imageRef = imageRef[:at]
	}
	slash := strings.LastIndex(imageRef, "/")
	colon := strings.LastIndex(imageRef, ":")
	if colon > slash {
		return imageRef[:colon]
	}
	return imageRef
}
