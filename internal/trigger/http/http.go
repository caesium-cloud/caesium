package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	stdhttp "net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	jsvc "github.com/caesium-cloud/caesium/api/rest/service/job"
	"github.com/caesium-cloud/caesium/internal/job"
	"github.com/caesium-cloud/caesium/internal/jobdef/secret"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/trigger"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
)

type HTTP struct {
	trigger.Trigger
	id     uuid.UUID
	config Config
	now    func() time.Time

	secretResolver secret.Resolver
	listJobs       func(context.Context, string) (models.Jobs, error)
	runJob         func(context.Context, *models.Job, map[string]string, string) error
	// runGuardedJob runs a job whose admission carries a fire's start guard
	// (WithFireStartGuard).
	runGuardedJob func(context.Context, *models.Job, map[string]string, string, func(string) error) error
}

var (
	ErrInvalidSignature = errors.New("invalid signature")
	ErrReplayedRequest  = errors.New("replayed request")
)

type Option func(*HTTP)

func WithNow(fn func() time.Time) Option {
	return func(h *HTTP) {
		h.now = fn
	}
}

func WithSecretResolver(resolver secret.Resolver) Option {
	return func(h *HTTP) {
		h.secretResolver = resolver
	}
}

func WithListJobs(fn func(context.Context, string) (models.Jobs, error)) Option {
	return func(h *HTTP) {
		h.listJobs = fn
	}
}

func WithRunJob(fn func(context.Context, *models.Job, map[string]string, string) error) Option {
	return func(h *HTTP) {
		if fn != nil {
			h.runJob = fn
		}
	}
}

type FireOptions struct {
	Priority string
	// Allows, when set, confines the fire to the trigger's jobs it accepts
	// (by exact stored alias and namespace); the others are not run.
	Allows func(alias, namespace string) bool
	// StartGuard, when set, is passed into every fired job's admission
	// (job.WithStartNamespaceGuard) and checked inside the admission
	// transaction against the job's namespace there.
	StartGuard func(job *models.Job, namespace string) error
	// OnGuardedRunError, when set, is called with a guarded job's run error
	// after the run returned, outside any admission transaction (to audit
	// a StartGuard refusal).
	OnGuardedRunError func(job *models.Job, err error)
}

type FireOption func(*FireOptions)

func WithPriority(priority string) FireOption {
	return func(opts *FireOptions) {
		opts.Priority = strings.TrimSpace(priority)
	}
}

// WithFireScope confines a manual fire to the jobs allows accepts
// (identity-and-access A6): a job that joined the trigger after the request
// was authorised, or whose alias is outside a job-scoped key's scope, is not
// run.
func WithFireScope(allows func(alias, namespace string) bool) FireOption {
	return func(opts *FireOptions) {
		opts.Allows = allows
	}
}

// WithFireStartGuard carries the caller's namespace authority into each fired
// job's admission (identity-and-access A6), so a job moved out of the
// caller's namespaces after the request was authorised is never admitted.
func WithFireStartGuard(guard func(job *models.Job, namespace string) error) FireOption {
	return func(opts *FireOptions) {
		opts.StartGuard = guard
	}
}

// WithGuardedRunError reports each guarded job's run error once the run
// returned. The admission guard runs inside the admission transaction, so a
// refusal is recorded here rather than from the guard.
func WithGuardedRunError(fn func(job *models.Job, err error)) FireOption {
	return func(opts *FireOptions) {
		opts.OnGuardedRunError = fn
	}
}

func New(t *models.Trigger, opts ...Option) (*HTTP, error) {
	if t.Type != models.TriggerTypeHTTP {
		return nil, fmt.Errorf("trigger is %v not %v", t.Type, models.TriggerTypeHTTP)
	}

	cfg, err := parseConfig(t.Configuration)
	if err != nil {
		return nil, err
	}

	h := &HTTP{
		id:             t.ID,
		config:         cfg,
		now:            time.Now,
		secretResolver: defaultSecretResolver,
		listJobs:       defaultListJobs,
		runJob:         defaultRunJob,
		runGuardedJob:  defaultRunGuardedJob,
	}

	for _, opt := range opts {
		opt(h)
	}

	return h, nil
}

func (h *HTTP) Listen(ctx context.Context) {
	log.Info(
		"trigger listening",
		"id", h.id,
		"type", models.TriggerTypeHTTP)

	if err := h.Fire(ctx); err != nil {
		log.Error("trigger fire failure", "id", h.id, "error", err)
	}
}

func (h *HTTP) Fire(ctx context.Context) error {
	return h.FireWithParams(ctx, nil)
}

func (h *HTTP) FireWithParams(ctx context.Context, params map[string]string, opts ...FireOption) error {
	log.Info(
		"trigger firing",
		"id", h.id,
		"type", models.TriggerTypeHTTP)

	var fireOptions FireOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&fireOptions)
		}
	}

	jobs, err := h.listJobs(ctx, h.id.String())
	if err != nil {
		return err
	}

	log.Info("running jobs", "count", len(jobs))

	mergedParams := h.config.mergedParams(params)

	for _, j := range jobs {
		jobModel := j
		if jobModel == nil {
			log.Warn("skipping nil job", "trigger_id", h.id)
			continue
		}
		if fireOptions.Allows != nil && !fireOptions.Allows(jobModel.Alias, jobModel.Namespace) {
			log.Warn("manual fire: skipping a job outside the caller's scope", "trigger_id", h.id, "job_id", jobModel.ID)
			continue
		}
		if jobModel.Paused {
			log.Info("skipping paused job", "id", j.ID)
			continue
		}
		runtimeParams := cloneParams(mergedParams)
		priority := fireOptions.Priority
		if startGuard := fireOptions.StartGuard; startGuard != nil {
			guard := func(namespace string) error { return startGuard(jobModel, namespace) }
			go func(jobModel *models.Job, params map[string]string, priority string) {
				if err := h.runGuardedJob(context.WithoutCancel(ctx), jobModel, params, priority, guard); err != nil {
					log.Error("job run failure", "id", jobModel.ID, "error", err)
					if fireOptions.OnGuardedRunError != nil {
						fireOptions.OnGuardedRunError(jobModel, err)
					}
				}
			}(jobModel, runtimeParams, priority)
			continue
		}
		go func(jobModel *models.Job, params map[string]string, priority string) {
			if err := h.runJob(context.WithoutCancel(ctx), jobModel, params, priority); err != nil {
				log.Error("job run failure", "id", jobModel.ID, "error", err)
			}
		}(jobModel, runtimeParams, priority)
	}

	return nil
}

func (h *HTTP) Path() string {
	return h.config.Path
}

func (h *HTTP) MergeParams(params map[string]string) map[string]string {
	return h.config.mergedParams(params)
}

func (h *HTTP) ExtractWebhookParams(ctx context.Context, req *stdhttp.Request, body []byte) (map[string]string, error) {
	resolvedSecret, err := h.resolveSecret(ctx, h.config.Secret)
	if err != nil {
		return nil, err
	}
	if h.config.BitbucketPush != nil && strings.TrimSpace(resolvedSecret) == "" {
		return nil, ErrInvalidSignature
	}
	var signedTimestamp string
	if h.config.TimestampHeader != "" {
		signedTimestamp = req.Header.Get(h.config.TimestampHeader)
	}
	if !validateSignature(req, body, resolvedSecret, h.config.SignatureScheme, h.config.SignatureHeader, signedTimestamp) {
		return nil, ErrInvalidSignature
	}
	if err := h.validateTimestamp(req); err != nil {
		return nil, err
	}
	params := extractParams(body, h.config.ParamMapping)
	if filter := h.config.BitbucketPush; filter != nil {
		sha, err := pushCommit(filter, req.Header.Get("X-Event-Key"), body)
		if err != nil {
			return nil, err
		}
		params["SHA"] = sha
		params["BRANCH"] = filter.Branch
		params["REPOSITORY"] = filter.Repository
	}
	return params, nil
}

// validateTimestamp checks the timestamp header for replay protection.
// Only enforced when a timestampHeader is configured and the scheme is HMAC-based.
func (h *HTTP) validateTimestamp(req *stdhttp.Request) error {
	header := h.config.TimestampHeader
	if header == "" {
		return nil
	}

	scheme := h.config.SignatureScheme
	if scheme == "" {
		scheme = signatureSchemeHMACSHA256
	}
	if scheme != signatureSchemeHMACSHA256 && scheme != signatureSchemeHMACSHA1 {
		return nil
	}

	tsValue := req.Header.Get(header)
	if tsValue == "" {
		return ErrReplayedRequest
	}

	ts, err := parseTimestamp(tsValue)
	if err != nil {
		return ErrReplayedRequest
	}

	age := h.now().Sub(ts)
	if age < 0 {
		age = -age
	}
	if age > h.config.maxTimestampAgeDuration() {
		return ErrReplayedRequest
	}
	return nil
}

func (h *HTTP) ID() uuid.UUID {
	return h.id
}

var (
	defaultSecretResolver secret.Resolver

	defaultListJobs = func(ctx context.Context, triggerID string) (models.Jobs, error) {
		req := &jsvc.ListRequest{TriggerID: triggerID}
		return jsvc.Service(ctx).List(req)
	}

	defaultRunJob = func(ctx context.Context, j *models.Job, params map[string]string, priority string) error {
		return defaultRunGuardedJob(ctx, j, params, priority, nil)
	}

	defaultRunGuardedJob = func(ctx context.Context, j *models.Job, params map[string]string, priority string, guard func(namespace string) error) error {
		if j == nil {
			return fmt.Errorf("job is nil")
		}
		opts := []job.JobOption{job.WithParams(params)}
		if strings.TrimSpace(priority) != "" {
			opts = append(opts, job.WithPriorityOverride(priority))
		}
		if guard != nil {
			opts = append(opts, job.WithStartNamespaceGuard(guard))
		}
		return job.New(j, opts...).Run(ctx)
	}
)

func SetSecretResolver(resolver secret.Resolver) {
	defaultSecretResolver = resolver
}

func cloneParams[K comparable, V any](params map[K]V) map[K]V {
	if len(params) == 0 {
		return map[K]V{}
	}
	return maps.Clone(params)
}

func parseConfig(raw string) (Config, error) {
	cfg := Config{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return cfg.withDefaults(), nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return Config{}, fmt.Errorf("parse trigger configuration: %w", err)
	}
	cfg = cfg.withDefaults()
	if filter := cfg.BitbucketPush; filter != nil {
		if err := filter.Validate(cfg.Secret, cfg.SignatureScheme, cfg.SignatureHeader, cfg.TimestampHeader); err != nil {
			return Config{}, err
		}
		cfg.SignatureHeader = "X-Hub-Signature"
		// Run parameter names are uppercased for the environment. Remove aliases
		// so a mapped field or default cannot replace the selected tip.
		for _, m := range []map[string]string{cfg.DefaultParams, cfg.ParamMapping} {
			for key := range m {
				switch strings.ToUpper(key) {
				case "SHA", "BRANCH", "REPOSITORY":
					delete(m, key)
				}
			}
		}
	}
	return cfg, nil
}

// parseTimestamp parses a timestamp value as either Unix epoch seconds or RFC3339.
func parseTimestamp(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if epoch, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Unix(epoch, 0), nil
	}
	return time.Parse(time.RFC3339, value)
}

func (h *HTTP) resolveSecret(ctx context.Context, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || !strings.HasPrefix(value, "secret://") {
		return value, nil
	}
	if h.secretResolver == nil {
		return "", fmt.Errorf("secret resolver is not configured")
	}
	if err := h.checkSecretScope(ctx, value); err != nil {
		return "", err
	}
	return h.secretResolver.Resolve(ctx, value)
}

// checkSecretScope applies namespace secret rules to the trigger's secret: it
// belongs to the trigger's jobs, so every namespace those jobs live in must
// allow the reference (a trigger shared across namespaces needs all of them).
// A trigger with no jobs is checked against the default namespace. With no
// policy rules anywhere this is a no-op and lists nothing.
func (h *HTTP) checkSecretScope(ctx context.Context, ref string) error {
	if !secret.ScopingActive() {
		return nil
	}
	jobs, err := h.listJobs(ctx, h.id.String())
	if err != nil {
		return fmt.Errorf("list trigger jobs for the secret scope check: %w", err)
	}
	seen := make(map[string]struct{}, len(jobs))
	namespaces := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if j == nil {
			continue
		}
		namespace := models.NamespaceOrDefault(j.Namespace)
		if _, ok := seen[namespace]; ok {
			continue
		}
		seen[namespace] = struct{}{}
		namespaces = append(namespaces, namespace)
	}
	if len(namespaces) == 0 {
		namespaces = append(namespaces, models.DefaultNamespace)
	}
	slices.Sort(namespaces)
	for _, namespace := range namespaces {
		if err := secret.ForNamespace(h.secretResolver, namespace).Allow(ref); err != nil {
			return err
		}
	}
	return nil
}
