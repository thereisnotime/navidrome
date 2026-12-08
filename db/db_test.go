package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/navidrome/navidrome/conf/configtest"
	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/db/sqlb"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/tests"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func TestDB(t *testing.T) {
	tests.Init(t, false)
	log.SetLevel(log.LevelFatal)
	RegisterFailHandler(Fail)
	RunSpecs(t, "DB Suite")
}

var _ = configtest.RestoreAfterEachSpec()

var _ = DescribeTable("FilePath",
	func(dsn, expected string) {
		Expect(db.FilePath(dsn)).To(Equal(expected))
	},
	Entry("plain path", "/data/navidrome.db", "/data/navidrome.db"),
	Entry("path with DSN options", "/data/navidrome.db?cache=shared&_journal_mode=WAL", "/data/navidrome.db"),
	Entry("file URI", "file:/data/navidrome.db?cache=shared", "/data/navidrome.db"),
	Entry("file URI with escapes", "file:/data/navidrome%20data.db?mode=rw", "/data/navidrome data.db"),
	Entry("file URI with a fragment", "file:/data/navidrome.db#frag", "/data/navidrome.db"),
	Entry("file URI with localhost authority", "file://localhost/data/navidrome.db?mode=ro", "/data/navidrome.db"),
	Entry("file URI with empty authority", "file:///data/navidrome.db", "/data/navidrome.db"),
	Entry("plain path with a percent sign", "/data/100%25/navidrome.db?cache=shared", "/data/100%25/navidrome.db"),
	Entry("in-memory", ":memory:", ""),
	Entry("in-memory URI", "file::memory:?cache=shared&_foreign_keys=on", ""),
)

var _ = DescribeTable("IsBusy",
	func(err error, expected bool) {
		Expect(db.IsBusy(err)).To(Equal(expected))
	},
	Entry("SQLITE_BUSY", sqlite3.Error{Code: sqlite3.ErrBusy}, true),
	Entry("SQLITE_BUSY_SNAPSHOT", sqlite3.Error{Code: sqlite3.ErrBusy, ExtendedCode: sqlite3.ErrBusySnapshot}, true),
	Entry("a wrapped SQLITE_BUSY", fmt.Errorf("persisting: %w", sqlite3.Error{Code: sqlite3.ErrBusy}), true),
	Entry("another SQLite error", sqlite3.Error{Code: sqlite3.ErrConstraint}, false),
	Entry("a non-SQLite error", errors.New("database is locked"), false),
	Entry("nil", nil, false),
)

var _ = Describe("IsSchemaEmpty", func() {
	var database *sql.DB
	var ctx context.Context
	BeforeEach(func() {
		ctx = GinkgoT().Context()
		path := "file::memory:"
		database, _ = sql.Open(db.Dialect, path)
	})

	It("returns false if the goose metadata table is found", func() {
		_, err := database.ExecContext(ctx, "create table goose_db_version (id primary key);")
		Expect(err).ToNot(HaveOccurred())
		Expect(db.IsSchemaEmpty(ctx, database)).To(BeFalse())
	})

	It("returns true if the schema is brand new", func() {
		Expect(db.IsSchemaEmpty(ctx, database)).To(BeTrue())
	})
})

var _ = Describe("Default DSN options", func() {
	It("lets a reader query a table while another connection holds an open write on it", func() {
		ctx := GinkgoT().Context()
		// go-sqlite3 passes URI parameters such as cache= on to SQLite only for file: DSNs
		_, options, _ := strings.Cut(consts.DefaultDbPath, "?")
		database, err := sql.Open(db.Dialect, "file:"+filepath.Join(GinkgoT().TempDir(), "test.db")+"?"+options)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(database.Close)
		_, err = database.ExecContext(ctx, "CREATE TABLE item (id INTEGER PRIMARY KEY)")
		Expect(err).ToNot(HaveOccurred())

		writer, err := database.Conn(ctx)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(writer.Close)
		tx, err := writer.BeginTx(ctx, nil)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(tx.Rollback)
		_, err = tx.ExecContext(ctx, "INSERT INTO item (id) VALUES (1)")
		Expect(err).ToNot(HaveOccurred())

		reader, err := database.Conn(ctx)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(reader.Close)
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var count int
		Expect(reader.QueryRowContext(readCtx, "SELECT count(*) FROM item").Scan(&count)).To(Succeed())
		Expect(count).To(BeZero())
	})
})

type failingRunner struct{ err error }

func (f failingRunner) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, f.err
}

func (f failingRunner) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, f.err
}

var _ = Describe("SQLite error classification", func() {
	var hook *test.Hook
	BeforeEach(func() {
		db.Db()
		var l *logrus.Logger
		l, hook = test.NewNullLogger()
		prevLogger := log.SetDefaultLogger(l)
		prevLevel := log.CurrentLevel()
		log.SetLevel(log.LevelTrace)
		DeferCleanup(func() {
			log.SetDefaultLogger(prevLogger)
			log.SetLevel(prevLevel)
		})
	})

	run := func(ctx context.Context, err error) *logrus.Entry {
		_, _ = sqlb.Expr("SELECT 1").Exec(ctx, failingRunner{err: err})
		return hook.LastEntry()
	}

	It("logs a busy error as a warning, with its codes, when the caller will retry", func() {
		entry := run(sqlb.WithRetry(GinkgoT().Context()), sqlite3.Error{Code: sqlite3.ErrBusy, ExtendedCode: sqlite3.ErrBusySnapshot})
		Expect(entry.Level).To(Equal(logrus.WarnLevel))
		Expect(entry.Data).To(HaveKeyWithValue("sqliteCode", int(sqlite3.ErrBusy)))
		Expect(entry.Data).To(HaveKeyWithValue("sqliteExtended", int(sqlite3.ErrBusySnapshot)))
	})

	It("logs other SQLite errors as errors", func() {
		entry := run(sqlb.WithRetry(GinkgoT().Context()), sqlite3.Error{Code: sqlite3.ErrConstraint})
		Expect(entry.Level).To(Equal(logrus.ErrorLevel))
		Expect(entry.Data).To(HaveKeyWithValue("sqliteCode", int(sqlite3.ErrConstraint)))
	})
})
