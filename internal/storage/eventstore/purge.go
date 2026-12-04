package eventstore

import (
	"context"
	"fmt"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/jackc/pgx/v5"
)

// TopicChunk is one events chunk that holds rows of a topic.
type TopicChunk struct {
	Schema, Name string
	RangeStart   time.Time
	RangeEnd     time.Time
	Compressed   bool
	Rows         int64
}

// QualifiedName is the chunk's quoted, schema-qualified table name.
func (c TopicChunk) QualifiedName() string { return pgx.Identifier{c.Schema, c.Name}.Sanitize() }

// PurgeOptions configures [Repository.PurgeTopic].
type PurgeOptions struct {
	Topic     string
	BatchSize int
	// Pause is the sleep between batches, so the purge yields to ingest.
	Pause  time.Duration
	DryRun bool
	// Progress, when set, is called after each batch and each phase.
	Progress func(PurgeProgress)
}

// PurgeProgress reports one step of a purge.
type PurgeProgress struct {
	Chunk   string // "" for the compressed phase
	Deleted int64  // in this step
	Total   int64  // so far, this chunk or phase
}

// PurgeResult summarises a purge.
type PurgeResult struct {
	Chunks              []TopicChunk
	DeletedUncompressed int64
	DeletedCompressed   int64
	Remaining           int64
}

// TopicChunks lists every events chunk holding rows of topic, oldest first.
func (r *Repository) TopicChunks(ctx context.Context, topic string) ([]TopicChunk, error) {
	const op = "eventstore.Repository.TopicChunks"

	rows, err := r.pool.Query(ctx, `
		SELECT chunk_schema, chunk_name, range_start, range_end, is_compressed
		FROM timescaledb_information.chunks
		WHERE hypertable_schema = current_schema() AND hypertable_name = 'events'
		ORDER BY range_start`)
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list event chunks").WithOp(op)
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (TopicChunk, error) {
		var c TopicChunk
		return c, row.Scan(&c.Schema, &c.Name, &c.RangeStart, &c.RangeEnd, &c.Compressed)
	})
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list event chunks").WithOp(op)
	}

	// Counted through the hypertable by time range: grouping by tableoid is
	// not supported over compressed batches.
	var out []TopicChunk
	for _, c := range all {
		if err := r.pool.QueryRow(ctx,
			`SELECT count(*) FROM events WHERE topic = $1 AND time >= $2 AND time < $3`,
			topic, c.RangeStart, c.RangeEnd).Scan(&c.Rows); err != nil {
			return nil, errs.Wrap(err, errs.CodeUnavailable, "could not count events").WithOp(op).WithDetail("chunk", c.Name)
		}
		if c.Rows > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

// PurgeTopic deletes every row of opts.Topic.
//
// Rows that are not compressed are deleted from each chunk's own table in
// batches of opts.BatchSize. Compressed rows are then removed by a single
// DELETE on the hypertable filtered only by topic, a segmentby column, which
// TimescaleDB executes by dropping whole compressed batches without
// decompressing them. Any other predicate, a time bound included, would
// force decompression, so the topic is removed in full: rows written while
// the purge runs are removed too. Idempotent.
func (r *Repository) PurgeTopic(ctx context.Context, opts PurgeOptions) (PurgeResult, error) {
	const op = "eventstore.Repository.PurgeTopic"

	if opts.Topic == "" {
		return PurgeResult{}, errs.New(errs.CodeInvalidArgument, "a topic is required").WithOp(op)
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 5000
	}
	progress := opts.Progress
	if progress == nil {
		progress = func(PurgeProgress) {}
	}

	chunks, err := r.TopicChunks(ctx, opts.Topic)
	if err != nil {
		return PurgeResult{}, err
	}
	res := PurgeResult{Chunks: chunks}
	if opts.DryRun {
		for _, c := range chunks {
			res.Remaining += c.Rows
		}
		return res, nil
	}

	anyCompressed := false
	for _, c := range chunks {
		anyCompressed = anyCompressed || c.Compressed
		total, err := r.purgeChunkHeap(ctx, c, opts, progress)
		res.DeletedUncompressed += total
		if err != nil {
			return res, err
		}
	}

	if anyCompressed {
		before, err := r.countTopic(ctx, opts.Topic)
		if err != nil {
			return res, err
		}
		if err := r.inTx(ctx, "5min", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM events WHERE topic = $1`, opts.Topic)
			return err
		}); err != nil {
			return res, errs.Wrap(err, errs.CodeUnavailable, "could not delete compressed events").WithOp(op)
		}
		after, err := r.countTopic(ctx, opts.Topic)
		if err != nil {
			return res, err
		}
		res.DeletedCompressed = before - after
		progress(PurgeProgress{Deleted: res.DeletedCompressed, Total: res.DeletedCompressed})
	}

	res.Remaining, err = r.countTopic(ctx, opts.Topic)
	return res, err
}

// purgeChunkHeap batch-deletes the uncompressed rows of topic in one chunk.
// ONLY on the chunk table reads its plain heap: without it, TimescaleDB
// expands the scan into the compressed batches as well.
func (r *Repository) purgeChunkHeap(ctx context.Context, c TopicChunk, opts PurgeOptions, progress func(PurgeProgress)) (int64, error) {
	const op = "eventstore.Repository.purgeChunkHeap"

	table := c.QualifiedName()
	q := fmt.Sprintf(`
		WITH d AS (SELECT id, time FROM ONLY %[1]s WHERE topic = $1 LIMIT $2)
		DELETE FROM ONLY %[1]s e USING d WHERE e.id = d.id AND e.time = d.time`, table)

	var total int64
	for {
		var n int64
		err := r.inTx(ctx, "60s", func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, q, opts.Topic, opts.BatchSize)
			n = tag.RowsAffected()
			return err
		})
		if err != nil {
			return total, errs.Wrap(err, errs.CodeUnavailable, "could not delete events").WithOp(op).WithDetail("chunk", c.Name)
		}
		if n == 0 {
			return total, nil
		}
		total += n
		progress(PurgeProgress{Chunk: c.Name, Deleted: n, Total: total})

		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(opts.Pause):
		}
	}
}

func (r *Repository) countTopic(ctx context.Context, topic string) (int64, error) {
	var n int64
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE topic = $1`, topic).Scan(&n); err != nil {
		return 0, errs.Wrap(err, errs.CodeUnavailable, "could not count events").WithOp("eventstore.Repository.countTopic")
	}
	return n, nil
}

// inTx runs fn in its own transaction with a short lock wait, so a purge
// gives way to the compression job and ingest instead of queueing them.
func (r *Repository) inTx(ctx context.Context, statementTimeout string, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+statementTimeout+"'"); err != nil {
			return err
		}
		return fn(tx)
	})
}
