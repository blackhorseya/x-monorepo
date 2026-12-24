package eventbus_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill"
	wsql "github.com/ThreeDotsLabs/watermill-sql/v4/pkg/sql"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/blackhorseya/x-monorepo/pkgs/platform/config"
	"github.com/blackhorseya/x-monorepo/pkgs/platform/eventbus"
	"github.com/blackhorseya/x-monorepo/pkgs/platform/postgres/pgtest"
	platformredis "github.com/blackhorseya/x-monorepo/pkgs/platform/redis"
	"github.com/blackhorseya/x-monorepo/pkgs/platform/redis/redistest"
)

// The tests here go through a PeriodicReader, the reader an OTLP push uses: it
// exports nothing for a round in which a callback returns an error, while a
// ManualReader still fills the data next to that error.

// lastExport is an Exporter that keeps the gauges of the newest export.
type lastExport struct {
	mu     sync.Mutex
	count  int
	gauges map[string]map[attribute.Distinct]float64
}

func (e *lastExport) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (e *lastExport) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

// Export copies the values out: the reader reuses rm after the call.
func (e *lastExport) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.count++
	e.gauges = map[string]map[attribute.Distinct]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			values := map[attribute.Distinct]float64{}
			switch data := met.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					values[dp.Attributes.Equivalent()] = float64(dp.Value)
				}
			case metricdata.Gauge[float64]:
				for _, dp := range data.DataPoints {
					values[dp.Attributes.Equivalent()] = dp.Value
				}
			}
			e.gauges[met.Name] = values
		}
	}
	return nil
}

func (e *lastExport) ForceFlush(context.Context) error { return nil }
func (e *lastExport) Shutdown(context.Context) error   { return nil }

func (e *lastExport) value(name string, k attribute.Distinct) (float64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.gauges[name][k]
	return v, ok
}

// pushed registers Lag on a provider whose only reader pushes to the returned
// exporter. flush runs one collection and export and returns how many exports it
// made, with the collection's error.
func pushed(t *testing.T, opts eventbus.LagOptions) (exp *lastExport, flush func() (int, error), unregister func()) {
	t.Helper()
	exp = &lastExport{}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(time.Hour))))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	reg, err := eventbus.Lag(mp, opts)
	if err != nil {
		t.Fatal(err)
	}
	unregister = func() {
		if err := reg.Unregister(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = reg.Unregister() })
	flush = func() (int, error) {
		exp.mu.Lock()
		before := exp.count
		exp.mu.Unlock()
		err := mp.ForceFlush(context.Background())
		exp.mu.Lock()
		defer exp.mu.Unlock()
		return exp.count - before, err
	}
	return exp, flush, unregister
}

// series is one gauge series Lag is expected to report.
type series struct {
	name string
	key  attribute.Distinct
}

// failingFixture is a Lag over one healthy and one breakable object of each
// kind it queries.
type failingFixture struct {
	opts eventbus.LagOptions
	// healthy stays reported after breakSome, broken disappears.
	healthy, broken []series
	// breakSome makes one query of each kind fail: four in total. Dropping the
	// offsets table breaks both the lag and the outbox query of its topic.
	breakSome func()
}

func newFailingFixture(t *testing.T) failingFixture {
	t.Helper()
	c := context.Background()
	tel := pgtest.Telemetry(t)
	db := pgtest.DB(t, config.Postgres{URL: pgtest.URL(t)}, tel)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := sqlDB.ExecContext(c, q); err != nil {
			t.Fatal(err)
		}
	}
	drop := func() {
		exec("DROP SCHEMA IF EXISTS collecttest CASCADE")
		exec("DROP SCHEMA IF EXISTS collectbad CASCADE")
	}
	drop()
	t.Cleanup(drop)
	exec("CREATE SCHEMA collecttest")
	exec("CREATE SCHEMA collectbad")

	const (
		good      = "collecttest.v1.Good"
		bad       = "collecttest.v1.Bad"
		parked    = "collecttest.v1.Parked"
		parkedBad = "collecttest.v1.ParkedBad"
	)
	init, err := wsql.NewSubscriber(wsql.BeginnerFromStdSQL(sqlDB), wsql.SubscriberConfig{
		ConsumerGroup:  "init",
		SchemaAdapter:  wsql.DefaultPostgreSQLSchema{GenerateMessagesTableName: eventbus.TableName, GeneratePayloadType: func(string) string { return "BYTEA" }},
		OffsetsAdapter: wsql.DefaultPostgreSQLOffsetsAdapter{GenerateMessagesOffsetsTableName: eventbus.OffsetsTableName},
	}, watermill.NopLogger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{good, bad, parked, parkedBad} {
		if err := init.SubscribeInitialize(topic); err != nil {
			t.Fatal(err)
		}
	}
	for _, schema := range []string{"collecttest", "collectbad"} {
		exec("CREATE TABLE " + schema + ".inbox (message_id VARCHAR(36) PRIMARY KEY, consumed_at TIMESTAMPTZ NOT NULL DEFAULT now())")
	}

	lag := func(topic string) series {
		return series{"eventbus.consumer.lag", cursorKey(topic, "collector", "postgres")}
	}
	poison := func(topic string) series {
		return series{"eventbus.poison.messages", key(attribute.String("topic", topic))}
	}
	outbox := func(topic string) series {
		return series{"eventbus.outbox.rows", key(attribute.String("table", eventbus.TableName(topic)))}
	}
	inbox := func(schema string) series {
		return series{"eventbus.inbox.rows", key(attribute.String("schema", schema))}
	}

	return failingFixture{
		opts: eventbus.LagOptions{
			DB:           db,
			Postgres:     []eventbus.Cursor{{Topic: bad, ConsumerGroup: "collector"}, {Topic: good, ConsumerGroup: "collector"}},
			PoisonTopics: []string{parkedBad, parked},
			OutboxTables: []string{eventbus.TableName(bad), eventbus.TableName(good)},
			InboxSchemas: []string{"collectbad", "collecttest"},
		},
		healthy: []series{lag(good), poison(parked), outbox(good), inbox("collecttest")},
		broken:  []series{lag(bad), poison(parkedBad), outbox(bad), inbox("collectbad")},
		breakSome: func() {
			t.Helper()
			exec("DROP TABLE " + eventbus.OffsetsTableName(bad))
			exec("DROP TABLE " + eventbus.TableName(parkedBad))
			exec("DROP TABLE collectbad.inbox")
		},
	}
}

func TestLag_FailedQueryKeepsTheExport(t *testing.T) {
	f := newFailingFixture(t)
	exp, flush, _ := pushed(t, f.opts)

	if n, err := flush(); n != 1 || err != nil {
		t.Fatalf("healthy round: %d exports, error %v", n, err)
	}
	for _, s := range append(append([]series{}, f.healthy...), f.broken...) {
		if _, ok := exp.value(s.name, s.key); !ok {
			t.Fatalf("healthy round: a %s series is missing", s.name)
		}
	}

	f.breakSome()
	if n, err := flush(); n != 1 {
		t.Fatalf("exports with failing queries = %d, want 1 (collection error: %v)", n, err)
	}
	for _, s := range f.healthy {
		if _, ok := exp.value(s.name, s.key); !ok {
			t.Errorf("%s of a healthy object is missing next to failing queries", s.name)
		}
	}
	for _, s := range f.broken {
		if v, ok := exp.value(s.name, s.key); ok {
			t.Errorf("%s of a failed query = %v, want no series", s.name, v)
		}
	}
}

func TestLag_CollectFailed(t *testing.T) {
	none := key()
	want := func(t *testing.T, exp *lastExport, flush func() (int, error), failed float64) {
		t.Helper()
		_, err := flush()
		v, ok := exp.value("eventbus.collect.failed", none)
		if !ok {
			t.Fatalf("eventbus.collect.failed is not reported, want %v (collection error: %v)", failed, err)
		}
		if v != failed {
			t.Fatalf("eventbus.collect.failed = %v, want %v (collection error: %v)", v, failed, err)
		}
	}

	t.Run("counts the failed queries of the round", func(t *testing.T) {
		f := newFailingFixture(t)
		exp, flush, _ := pushed(t, f.opts)
		want(t, exp, flush, 0)
		f.breakSome()
		want(t, exp, flush, 4)
		want(t, exp, flush, 4) // per round, not accumulated
	})

	t.Run("zero with nothing to query, gone once unregistered", func(t *testing.T) {
		exp, flush, unregister := pushed(t, eventbus.LagOptions{})
		want(t, exp, flush, 0)
		unregister()
		if _, err := flush(); err != nil {
			t.Fatal(err)
		}
		if v, ok := exp.value("eventbus.collect.failed", none); ok {
			t.Fatalf("eventbus.collect.failed after Unregister = %v, want no series", v)
		}
	})
}

func TestLag_FailedRedisQueryKeepsTheExport(t *testing.T) {
	c := context.Background()
	rdb, cleanup, err := platformredis.NewClient(config.Redis{URL: redistest.URL(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	const good, bad = "collecttest.v1.RedisGood", "collecttest.v1.RedisBad"
	t.Cleanup(func() { _ = rdb.Del(c, good, bad).Err() })
	if err := rdb.Del(c, good, bad).Err(); err != nil {
		t.Fatal(err)
	}
	// A key of the wrong type: XINFO GROUPS fails with something other than "no such key".
	if err := rdb.Set(c, bad, "not a stream", 0).Err(); err != nil {
		t.Fatal(err)
	}
	exp, flush, _ := pushed(t, eventbus.LagOptions{Redis: rdb, RedisStreams: []eventbus.Cursor{
		{Topic: bad, ConsumerGroup: "collector"}, {Topic: good, ConsumerGroup: "collector"},
	}})

	if n, err := flush(); n != 1 {
		t.Fatalf("exports with a failing redis query = %d, want 1 (collection error: %v)", n, err)
	}
	if v, ok := exp.value("eventbus.consumer.lag", cursorKey(good, "collector", "redis")); !ok || v != 0 {
		t.Errorf("lag of the healthy stream = %v (reported: %v), want 0", v, ok)
	}
	if v, ok := exp.value("eventbus.consumer.lag", cursorKey(bad, "collector", "redis")); ok {
		t.Errorf("lag of the failed query = %v, want no series", v)
	}
	if v, ok := exp.value("eventbus.collect.failed", key()); !ok || v != 1 {
		t.Errorf("eventbus.collect.failed = %v (reported: %v), want 1", v, ok)
	}
}
