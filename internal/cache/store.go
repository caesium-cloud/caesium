package cache

import (
	"context"
	"encoding/json"
	"time"

	"github.com/caesium-cloud/caesium/internal/authz"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	pkgtask "github.com/caesium-cloud/caesium/pkg/task"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Entry represents a cached task result.
type Entry struct {
	Hash             string
	JobID            uuid.UUID
	TaskName         string
	Result           string
	Output           map[string]string
	BranchSelections []string
	RunID            uuid.UUID
	TaskRunID        uuid.UUID
	// ResolvedImageDigest is the content digest folded into Hash when the
	// originating task ran with digest pinning on. Empty when pinning was off.
	ResolvedImageDigest string
	// HashInputBlob is the canonical, secret-redacted decomposition of the
	// HashInput that produced Hash (see cache.HashInput.CanonicalJSON). Stored
	// on the cache entry so a cache hit can be explained field-by-field, not
	// only attested by the opaque digest. nil when not computed.
	HashInputBlob []byte
	// Partitions is the normalized partition list a fan-out producer emitted.
	// It is what lets a CACHED producer still expand its group: the fan-out
	// expansion needs the list, and a cache hit skips the container that would
	// have printed it.
	//
	// nil vs a non-nil empty slice is a meaningful distinction here, and it is
	// established at the SOURCE, not invented at this layer: pkgtask.Markers
	// (pkg/task/partition.go's partitionAccumulator.finish) returns a non-nil
	// []Partition{} when a producer's log explicitly parsed a
	// `##caesium::partitions [...]` line — even `[]`, the documented way to
	// declare an empty work list — and nil when no such line was ever seen.
	// Both writer sites (internal/job/job.go, internal/worker/runtime_executor.go)
	// assign that value straight onto this field, and Put/Get preserve it end to
	// end (see entryToModel/modelToEntry). So: nil means no partition list was
	// ever RECORDED for this entry — every task that is not a fan-out producer,
	// and every entry written before this field existed — while a non-nil
	// (possibly zero-length) slice means the producer's execution genuinely
	// determined the list, even if it came out empty. A cache-hit call site
	// facing nil cannot tell "not a producer" from "a pre-fan-out entry for a
	// producer whose consumer now expects a group", so it must check separately
	// (run.Store.HasFanOutSuccessor) before trusting an empty read as onEmpty.
	Partitions []pkgtask.Partition `json:"partitions,omitempty"`
	CreatedAt  time.Time
	ExpiresAt  *time.Time
}

// EntryExpiry is the single decision every cache-entry writer makes about when
// an entry stops being valid. A nil result means "never expires", which Get()
// already honours (it only rejects a non-nil ExpiresAt in the past).
//
// `cache.ttl: never` (ttlNever) wins over any TTL, including the inherited
// CAESIUM_CACHE_TTL default: a step keyed purely on a content fingerprint —
// an infrastructure apply, a build artifact — should not be re-executed because
// a wall clock moved. A zero/negative ttl likewise means no expiry.
//
// It lives here rather than being reimplemented at each writer because the
// local lane, its fan-out publisher and the distributed worker all publish
// entries, and a lane that forgot the ttlNever check would expire exactly the
// entries the feature exists to keep.
func EntryExpiry(createdAt time.Time, ttl time.Duration, ttlNever bool) *time.Time {
	if ttlNever || ttl <= 0 {
		return nil
	}
	expiresAt := createdAt.Add(ttl)
	return &expiresAt
}

// Store provides cache operations backed by GORM.
type Store struct {
	db *gorm.DB
}

// NewStore creates a new cache store.
func NewStore(db *gorm.DB) *Store {
	return &Store{db: db}
}

// Get retrieves a cache entry by hash. Returns nil, false, nil if not found or expired.
func (s *Store) Get(hash string) (*Entry, bool, error) {
	var model models.TaskCache
	result := s.db.Where("hash = ?", hash).First(&model)
	if result.Error != nil {
		if result.Error == gorm.ErrRecordNotFound {
			return nil, false, nil
		}
		return nil, false, result.Error
	}

	// Check expiry
	if model.ExpiresAt != nil && model.ExpiresAt.Before(time.Now().UTC()) {
		return nil, false, nil
	}

	entry, err := modelToEntry(&model)
	if err != nil {
		return nil, false, err
	}
	return entry, true, nil
}

// Put stores a cache entry.
func (s *Store) Put(entry *Entry) error {
	model, err := entryToModel(entry)
	if err != nil {
		return err
	}

	if err := s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "hash"}},
		DoUpdates: clause.AssignmentColumns([]string{"job_id", "task_name", "result", "output", "branch_selections", "run_id", "task_run_id", "resolved_image_digest", "hash_input_blob", "partitions", "created_at", "expires_at"}),
	}).Create(model).Error; err != nil {
		return err
	}
	s.syncEntriesMetric()
	return nil
}

// Count returns the current number of persisted task cache entries.
func (s *Store) Count() (int64, error) {
	var count int64
	if err := s.db.Model(&models.TaskCache{}).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) syncEntriesMetric() {
	if count, err := s.Count(); err == nil {
		metrics.TaskCacheEntries.Set(float64(count))
	}
}

// SyncEntriesMetric publishes caesium_task_cache_entries from persisted state
// at startup so restarts reflect existing rows immediately.
func SyncEntriesMetric(ctx context.Context, conn *gorm.DB) {
	if conn == nil {
		return
	}
	var count int64
	if err := conn.WithContext(ctx).Model(&models.TaskCache{}).Count(&count).Error; err == nil {
		metrics.TaskCacheEntries.Set(float64(count))
	}
}

// maxPriorEntriesForShortCircuit bounds how many historical cache entries
// PriorEntriesByTask loads as short-circuit candidates. The proof
// (EquivalentPriorHash) substitutes the MOST-RECENT proven-equal prior, so
// ordering by created_at DESC and capping the scan loses nothing: an entry
// older than the N most recent could only win if every newer one differed, and
// a value reverting to a form last produced beyond the N-most-recent runs is a
// vanishingly rare case where conservatively re-running (a miss is always safe)
// is acceptable. The bound keeps the per-task scan O(1) instead of growing with
// run history.
const maxPriorEntriesForShortCircuit = 64

// PriorEntriesByTask returns up to maxPriorEntriesForShortCircuit of the
// most-recent non-expired cache entries for a (job, task) as PriorEntry
// candidates for the value-verified short-circuit (EquivalentPriorHash). It
// deliberately excludes the entry whose Hash equals excludeHash — that is the
// current re-execution's own (new) identity, which is never its own prior. Only
// Hash + Output + CreatedAt are needed by the proof, so this is a narrow
// projection; ordering by created_at DESC with a LIMIT keeps it cheap even for
// a task with a long run history. A query failure returns the error; the caller
// treats any failure as "no provable prior" and re-runs (a miss is always safe).
func (s *Store) PriorEntriesByTask(jobID uuid.UUID, taskName, excludeHash string) ([]PriorEntry, error) {
	if taskName == "" {
		return nil, nil
	}
	now := time.Now().UTC()
	var rows []models.TaskCache
	if err := s.db.
		Select("hash", "output", "created_at").
		Where("job_id = ? AND task_name = ? AND hash <> ? AND (expires_at IS NULL OR expires_at > ?)",
			jobID, taskName, excludeHash, now).
		Order("created_at DESC").
		Limit(maxPriorEntriesForShortCircuit).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	out := make([]PriorEntry, 0, len(rows))
	for i := range rows {
		m := &rows[i]
		var output map[string]string
		if len(m.Output) > 0 {
			if err := json.Unmarshal(m.Output, &output); err != nil {
				// A corrupt prior output cannot prove equality — skip it rather
				// than abort, so other valid candidates still apply.
				continue
			}
		}
		out = append(out, PriorEntry{
			Hash:      m.Hash,
			Output:    output,
			CreatedAt: m.CreatedAt.UnixNano(),
		})
	}
	return out, nil
}

// Invalidate removes cache entries for a specific task.
func (s *Store) Invalidate(jobID uuid.UUID, taskName string) error {
	res := s.db.Where("job_id = ? AND task_name = ?", jobID, taskName).
		Delete(&models.TaskCache{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		s.syncEntriesMetric()
	}
	return nil
}

// InvalidateJob removes all cache entries for a job.
func (s *Store) InvalidateJob(jobID uuid.UUID) error {
	res := s.db.Where("job_id = ?", jobID).Delete(&models.TaskCache{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		s.syncEntriesMetric()
	}
	return nil
}

// ListByJob returns all cache entries for a job.
func (s *Store) ListByJob(jobID uuid.UUID) ([]Entry, error) {
	return s.listByJob(s.db, jobID)
}

// ListByJobContext is ListByJob for a REST history read (identity-and-access
// B4). A cache entry carries the run id and result of the run that filled it,
// so under a history scope on ctx (authz.WithHistoryScope) only entries whose
// filling run sits in a namespace the caller may read are listed. The join is
// an inner join: an entry whose run row is gone has no provable owner and is
// hidden from a confined caller (never treated as "default"). Without a
// scope it is exactly ListByJob.
func (s *Store) ListByJobContext(ctx context.Context, jobID uuid.UUID) ([]Entry, error) {
	return s.listByJob(s.db.WithContext(ctx), jobID)
}

func (s *Store) listByJob(db *gorm.DB, jobID uuid.UUID) ([]Entry, error) {
	var cacheModels []models.TaskCache
	now := time.Now().UTC()
	q := db.Where("task_caches.job_id = ? AND (task_caches.expires_at IS NULL OR task_caches.expires_at > ?)", jobID, now)
	if db.Statement != nil && authz.Restricted(db.Statement.Context) {
		q = authz.NamespaceFilter(q.Select("task_caches.*").
			Joins("JOIN job_runs ON job_runs.id = task_caches.run_id"), "job_runs.namespace")
	}
	if err := q.Find(&cacheModels).Error; err != nil {
		return nil, err
	}

	entries := make([]Entry, 0, len(cacheModels))
	for i := range cacheModels {
		entry, err := modelToEntry(&cacheModels[i])
		if err != nil {
			return nil, err
		}
		entries = append(entries, *entry)
	}
	return entries, nil
}

// Prune removes expired entries. Returns count of deleted entries.
func (s *Store) Prune() (int, error) {
	now := time.Now().UTC()
	result := s.db.Where("expires_at IS NOT NULL AND expires_at <= ?", now).
		Delete(&models.TaskCache{})
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected > 0 {
		s.syncEntriesMetric()
	}
	return int(result.RowsAffected), nil
}

func modelToEntry(model *models.TaskCache) (*Entry, error) {
	entry := &Entry{
		Hash:                model.Hash,
		JobID:               model.JobID,
		TaskName:            model.TaskName,
		Result:              model.Result,
		RunID:               model.RunID,
		TaskRunID:           model.TaskRunID,
		ResolvedImageDigest: model.ResolvedImageDigest,
		CreatedAt:           model.CreatedAt,
		ExpiresAt:           model.ExpiresAt,
	}

	if len(model.HashInputBlob) > 0 {
		entry.HashInputBlob = append([]byte(nil), model.HashInputBlob...)
	}

	if len(model.Output) > 0 {
		if err := json.Unmarshal(model.Output, &entry.Output); err != nil {
			return nil, err
		}
	}

	if len(model.BranchSelections) > 0 {
		if err := json.Unmarshal(model.BranchSelections, &entry.BranchSelections); err != nil {
			return nil, err
		}
	}

	if len(model.Partitions) > 0 {
		if err := json.Unmarshal(model.Partitions, &entry.Partitions); err != nil {
			return nil, err
		}
	}

	return entry, nil
}

func entryToModel(entry *Entry) (*models.TaskCache, error) {
	model := &models.TaskCache{
		Hash:                entry.Hash,
		JobID:               entry.JobID,
		TaskName:            entry.TaskName,
		Result:              entry.Result,
		RunID:               entry.RunID,
		TaskRunID:           entry.TaskRunID,
		ResolvedImageDigest: entry.ResolvedImageDigest,
		CreatedAt:           entry.CreatedAt,
		ExpiresAt:           entry.ExpiresAt,
	}

	if len(entry.HashInputBlob) > 0 {
		model.HashInputBlob = datatypes.JSON(append([]byte(nil), entry.HashInputBlob...))
	}

	if len(entry.Output) > 0 {
		encoded, err := json.Marshal(entry.Output)
		if err != nil {
			return nil, err
		}
		model.Output = datatypes.JSON(encoded)
	}

	if len(entry.BranchSelections) > 0 {
		encoded, err := json.Marshal(entry.BranchSelections)
		if err != nil {
			return nil, err
		}
		model.BranchSelections = datatypes.JSON(encoded)
	}

	// Encoded with the struct's own JSON tags, NOT pkgtask.EncodePartitions.
	// EncodePartitions emits the canonical *wire* form, which flattens a
	// partition's scalar attributes to top-level object keys; unmarshalling that
	// back into a Partition (whose Attributes field is a nested "attributes"
	// object) silently drops them. This column exists to be read back, so the
	// two directions must be symmetric.
	//
	// Gated on != nil, NOT len() > 0: a producer that genuinely emitted zero
	// partitions (pkgtask.Markers.Partitions is a non-nil []Partition{} for an
	// explicit `##caesium::partitions []`, per entry.Partitions' doc above) must
	// still write the column (as "[]") so a later Get can tell "recorded,
	// empty" apart from "never recorded". Collapsing both to "leave the column
	// unset" is exactly the bug a pre-fan-out cache entry has for free — do not
	// reintroduce it here. This is the gate run.Store.HasFanOutSuccessor's
	// cache-hit callers depend on; if the parser ever stops distinguishing the
	// two (see pkg/task/partition.go's partitionAccumulator), this branch keeps
	// compiling but silently stops meaning anything.
	if entry.Partitions != nil {
		encoded, err := json.Marshal(entry.Partitions)
		if err != nil {
			return nil, err
		}
		model.Partitions = datatypes.JSON(encoded)
	}

	return model, nil
}
