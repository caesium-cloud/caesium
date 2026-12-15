package job

import (
	"context"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCheckExists(t *testing.T) {
	conn := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(conn) })

	now := time.Now().UTC()
	trig := &models.Trigger{ID: uuid.New(), Alias: "t", Type: models.TriggerTypeCron, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, conn.Create(trig).Error)

	j := &models.Job{ID: uuid.New(), TriggerID: trig.ID, Alias: "exists-job", Namespace: models.DefaultNamespace, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, conn.Create(j).Error)

	svc := ServiceWithDatabase(context.Background(), conn)
	require.NoError(t, svc.CheckExists(j.ID))
	require.ErrorIs(t, svc.CheckExists(uuid.New()), gorm.ErrRecordNotFound)

	// Soft-deleted jobs must be treated as absent, matching Get.
	require.NoError(t, conn.Delete(j).Error)
	require.ErrorIs(t, svc.CheckExists(j.ID), gorm.ErrRecordNotFound)
}
