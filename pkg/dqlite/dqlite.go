package dqlite

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caesium-cloud/caesium/pkg/dbtrace"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/canonical/go-dqlite/v3/client"
	_ "github.com/mattn/go-sqlite3"
	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/migrator"
	"gorm.io/gorm/schema"
)

const (
	// DriverName is the default driver name for dqlite.
	DriverName = "dqlite"

	defaultDatabaseName = "caesium"
	dqliteBusyTimeout   = 5 * time.Second
)

var (
	ErrNoNativeApp         = errors.New("dqlite: native app is not active")
	ErrUnsupportedPlatform = errors.New(`dqlite: embedded dqlite is only supported on Linux; on macOS run the Caesium server via Docker (e.g. "docker run -p 8080:8080 caesiumcloud/caesium:latest start") or set CAESIUM_DATABASE_TYPE=postgres`)
)

type Dialector struct {
	DriverName string
	DSN        string
	Conn       gorm.ConnPool
}

func Open(dsn string) gorm.Dialector {
	return &Dialector{DSN: dsn}
}

func (dialector Dialector) Name() string {
	return DriverName
}

func (dialector Dialector) Initialize(db *gorm.DB) (err error) {
	if dialector.DriverName == "" {
		dialector.DriverName = DriverName
	}
	databaseName := databaseNameFromDSN(dialector.DSN)

	applyConnectionPragmas := true
	if dialector.Conn != nil {
		db.ConnPool = dialector.Conn
	} else {
		// Native dqlite denies selected PRAGMA setters, including busy_timeout
		// and synchronous. Configure busy timeout through the native node option.
		// foreign_keys is supported and enabled by the native VFS on every handle.
		applyConnectionPragmas = false
		conn, err := openNativeConn(context.Background(), databaseName)
		if err != nil {
			return err
		}

		db.ConnPool = conn
	}

	if applyConnectionPragmas {
		if err := setConnectionPragmas(context.Background(), db.ConnPool); err != nil {
			return err
		}
	}

	var version string
	if err := db.ConnPool.QueryRowContext(context.Background(), "select sqlite_version()").Scan(&version); err != nil {
		return err
	}
	// https://www.sqlite.org/releaselog/3_35_0.html
	if compareVersion(version, "3.35.0") >= 0 {
		callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{
			CreateClauses:        []string{"INSERT", "VALUES", "ON CONFLICT", "RETURNING"},
			UpdateClauses:        []string{"UPDATE", "SET", "WHERE", "RETURNING"},
			DeleteClauses:        []string{"DELETE", "FROM", "WHERE", "RETURNING"},
			LastInsertIDReversed: true,
		})
	} else {
		callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{
			LastInsertIDReversed: true,
		})
	}

	maps.Copy(db.ClauseBuilders, dialector.ClauseBuilders())
	return
}

func databaseNameFromDSN(dsn string) string {
	name := strings.TrimSpace(dsn)
	if name == "" {
		return defaultDatabaseName
	}
	return name
}

const (
	unknownDataTypeInitialBurst = 5
	unknownDataTypeSampleEvery  = 500
)

var unknownDataTypeWarnings atomic.Uint64

func shouldLogDqliteWarning(level client.LogLevel, msg string) (emit bool, suppressed uint64) {
	if level != client.LogWarn || !isUnknownDataTypeWarning(msg) {
		return true, 0
	}
	n := unknownDataTypeWarnings.Add(1)
	if n <= unknownDataTypeInitialBurst {
		return true, 0
	}
	if (n-unknownDataTypeInitialBurst)%unknownDataTypeSampleEvery == 0 {
		return true, unknownDataTypeSampleEvery - 1
	}
	return false, 0
}

func dqliteLogFields(level client.LogLevel, msg string) []any {
	fields := []any{"dqlite_msg", msg, "source", "dqlite"}
	if level == client.LogWarn && isUnknownDataTypeWarning(msg) {
		fields = append(fields, "recent_db_statements", dbtrace.Recent(8))
	}
	return fields
}

func isUnknownDataTypeWarning(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "unknown data type: 0")
}

func setConnectionPragmas(ctx context.Context, conn gorm.ConnPool) error {
	for _, stmt := range []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// ClusterNode is a dqlite cluster member visible to the current native app.
type ClusterNode struct {
	ID       uint64
	Address  string
	Role     string
	IsLeader bool
}

func (dialector Dialector) ClauseBuilders() map[string]clause.ClauseBuilder {
	return map[string]clause.ClauseBuilder{
		"INSERT": func(c clause.Clause, builder clause.Builder) {
			if insert, ok := c.Expression.(clause.Insert); ok {
				if stmt, ok := builder.(*gorm.Statement); ok {
					if _, err := stmt.WriteString("INSERT "); err != nil {
						_ = stmt.AddError(err)
						return
					}
					if insert.Modifier != "" {
						if _, err := stmt.WriteString(insert.Modifier); err != nil {
							_ = stmt.AddError(err)
							return
						}
						if err := stmt.WriteByte(' '); err != nil {
							_ = stmt.AddError(err)
							return
						}
					}

					if _, err := stmt.WriteString("INTO "); err != nil {
						_ = stmt.AddError(err)
						return
					}
					if insert.Table.Name == "" {
						stmt.WriteQuoted(stmt.Table)
					} else {
						stmt.WriteQuoted(insert.Table)
					}
					return
				}
			}

			c.Build(builder)
		},
		"LIMIT": func(c clause.Clause, builder clause.Builder) {
			if limit, ok := c.Expression.(clause.Limit); ok && limit.Limit != nil {
				if *limit.Limit > 0 || limit.Offset > 0 {
					if *limit.Limit <= 0 {
						i := -1
						limit.Limit = &i
					}
					if _, err := builder.WriteString("LIMIT " + strconv.Itoa(*limit.Limit)); err != nil {
						_ = builder.AddError(err)
						return
					}
				}
				if limit.Offset > 0 {
					if _, err := builder.WriteString(" OFFSET " + strconv.Itoa(limit.Offset)); err != nil {
						_ = builder.AddError(err)
						return
					}
				}
			}
		},
		"FOR": func(c clause.Clause, builder clause.Builder) {
			if _, ok := c.Expression.(clause.Locking); ok {
				// SQLite3 does not support row-level locking.
				return
			}
			c.Build(builder)
		},
	}
}

func (dialector Dialector) DefaultValueOf(field *schema.Field) clause.Expression {
	if field.AutoIncrement {
		return clause.Expr{SQL: "NULL"}
	}

	// doesn't work, will raise error
	return clause.Expr{SQL: "DEFAULT"}
}

func (dialector Dialector) Migrator(db *gorm.DB) gorm.Migrator {
	return Migrator{migrator.Migrator{
		DB:                          db,
		Dialector:                   dialector,
		CreateIndexAfterCreateTable: true}}
}

func (dialector Dialector) BindVarTo(writer clause.Writer, stmt *gorm.Statement, v any) {
	if err := writer.WriteByte('?'); err != nil {
		panic(err)
	}
}

func (dialector Dialector) QuoteTo(writer clause.Writer, str string) {
	if err := writer.WriteByte('`'); err != nil {
		panic(err)
	}
	if strings.Contains(str, ".") {
		for idx, str := range strings.Split(str, ".") {
			if idx > 0 {
				if _, err := writer.WriteString(".`"); err != nil {
					panic(err)
				}
			}
			if _, err := writer.WriteString(str); err != nil {
				panic(err)
			}
			if err := writer.WriteByte('`'); err != nil {
				panic(err)
			}
		}
	} else {
		if _, err := writer.WriteString(str); err != nil {
			panic(err)
		}
		if err := writer.WriteByte('`'); err != nil {
			panic(err)
		}
	}
}

func (dialector Dialector) Explain(sql string, vars ...any) string {
	return logger.ExplainSQL(sql, nil, `"`, vars...)
}

func (dialector Dialector) DataTypeOf(field *schema.Field) string {
	switch field.DataType {
	case schema.Bool:
		return "numeric"
	case schema.Int, schema.Uint:
		if field.AutoIncrement && !field.PrimaryKey {
			// https://www.sqlite.org/autoinc.html
			return "integer PRIMARY KEY AUTOINCREMENT"
		} else {
			return "integer"
		}
	case schema.Float:
		return "real"
	case schema.String:
		return "text"
	case schema.Time:
		return "datetime"
	case schema.Bytes:
		return "blob"
	}

	return string(field.DataType)
}

func (dialectopr Dialector) SavePoint(tx *gorm.DB, name string) error {
	tx.Exec("SAVEPOINT " + name)
	return nil
}

func (dialectopr Dialector) RollbackTo(tx *gorm.DB, name string) error {
	tx.Exec("ROLLBACK TO SAVEPOINT " + name)
	return nil
}

func compareVersion(version1, version2 string) int {
	n, m := len(version1), len(version2)
	i, j := 0, 0
	for i < n || j < m {
		x := 0
		for ; i < n && version1[i] != '.'; i++ {
			x = x*10 + int(version1[i]-'0')
		}
		i++
		y := 0
		for ; j < m && version2[j] != '.'; j++ {
			y = y*10 + int(version2[j]-'0')
		}
		j++
		if x > y {
			return 1
		}
		if x < y {
			return -1
		}
	}
	return 0
}

// ClusterNodes returns the current list of nodes in the dqlite cluster.
func ClusterNodes(ctx context.Context) ([]client.NodeInfo, error) {
	v := env.Variables()
	if v.DatabaseType != "internal" && v.DatabaseType != DriverName {
		return nil, nil
	}

	c, err := client.New(ctx, v.NodeAddress)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()

	nodes, err := c.Cluster(ctx)
	if err != nil {
		return nil, err
	}
	for idx := range nodes {
		nodes[idx].Address = localNodeAddress(nodes[idx])
	}
	return nodes, nil
}

// RemovalReason is the machine-readable reason a member removal was refused.
type RemovalReason string

const (
	// RemovalNotClustered: this process is not running a dqlite node (an
	// external database backs it), so there is no raft membership to change.
	RemovalNotClustered RemovalReason = "not_clustered"
	// RemovalNoLeader: no leader could be reached or it stopped leading
	// mid-request. Retryable.
	RemovalNoLeader RemovalReason = "no_leader"
	// RemovalNotAMember: the leader's configuration has no member with this ID
	// (never a member, or already removed).
	RemovalNotAMember RemovalReason = "not_a_member"
	// RemovalLocalNode: the ID is the node serving the request.
	RemovalLocalNode RemovalReason = "local_node"
	// RemovalLeader: the ID is the current leader.
	RemovalLeader RemovalReason = "leader"
	// RemovalVoter: the member still votes. A lost member is demoted to spare
	// by go-dqlite's role adjustment (every 30 s by default) once enough live
	// voters exist; an unreachable voter is therefore retryable.
	RemovalVoter RemovalReason = "voter"
	// RemovalInsufficientVoters: the cluster has fewer than three voters, so
	// it has no fault tolerance to restore and membership is not changed.
	RemovalInsufficientVoters RemovalReason = "insufficient_voters"
	// RemovalReachable: a dqlite node answers at the member's address. Only a
	// member that is gone may be removed.
	RemovalReachable RemovalReason = "reachable"
	// RemovalVotersUnreachable: at least one voter does not answer. A cluster
	// that is already degraded is not reconfigured.
	RemovalVotersUnreachable RemovalReason = "voters_unreachable"
	// RemovalConfigurationChange: the leader is applying another membership
	// or role change and refuses overlapping ones. Retryable.
	RemovalConfigurationChange RemovalReason = "configuration_change_in_progress"
)

// MemberRecord is a raft configuration entry as the leader records it.
type MemberRecord struct {
	ID      uint64
	Address string
	// Role is "voter", "standby" or "spare".
	Role   string
	Leader bool
	// Reachable is the probe result for the member a removal targeted; nil
	// when it was not probed.
	Reachable *bool
}

// MemberRemoval describes a completed removal.
type MemberRemoval struct {
	Removed MemberRecord
	Leader  MemberRecord
	// Members is the leader's configuration after the removal.
	Members []MemberRecord
}

// MemberRemovalRefusal is returned when a removal was not attempted, or was
// refused by the leader. The configuration is unchanged.
type MemberRemovalRefusal struct {
	ID uint64
	// Reason is the first applicable reason; Reasons lists every applicable
	// membership-state reason in the same order, so a caller can see all that
	// would have to change.
	Reason  RemovalReason
	Reasons []RemovalReason
	Detail  string
	// Retryable reports that the same request may succeed later without any
	// operator action: a configuration change in flight, a leader election,
	// or a lost voter that role adjustment has yet to demote.
	Retryable bool
	// Member is the target as the leader records it; nil when it is not a
	// member.
	Member *MemberRecord
	Leader *MemberRecord
}

func (r *MemberRemovalRefusal) Error() string {
	return fmt.Sprintf("dqlite: refusing to remove member %d: %s: %s", r.ID, r.Reason, r.Detail)
}
