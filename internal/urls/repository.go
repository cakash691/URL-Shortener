package urls

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresRepository implements Repository with plain SQL.
type PostgresRepository struct {
	pool *pgxpool.Pool
}

var _ Repository = (*PostgresRepository)(nil) // compile-time interface check

// NewPostgresRepository returns a repository backed by pool.
func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool}
}

const columns = "id, short_key, long_url, created_at"

// FindByLongURL looks the URL up through the md5 index. Comparing the full
// URL as well guards against the (astronomically unlikely) md5 collision.
func (r *PostgresRepository) FindByLongURL(ctx context.Context, longURL string) (URL, error) {
	return r.queryOne(ctx, `SELECT `+columns+` FROM urls WHERE md5(long_url) = md5($1) AND long_url = $1`, longURL)
}

// FindByKey is the query behind every redirect; it uses the short_key index.
func (r *PostgresRepository) FindByKey(ctx context.Context, key string) (URL, error) {
	return r.queryOne(ctx, `SELECT `+columns+` FROM urls WHERE short_key = $1`, key)
}

// NextID takes the next value from the table's identity sequence. Sequences
// never hand out the same value twice, even under concurrency, which is what
// makes Base62-encoded keys collision-free.
func (r *PostgresRepository) NextID(ctx context.Context) (int64, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('urls', 'id'))`).Scan(&id)
	return id, err
}

// Insert adds the row unless one for the same long URL exists. ON CONFLICT
// makes the check and the insert a single atomic step, so two simultaneous
// requests can't both insert; the loser gets no row back and ErrDuplicate.
func (r *PostgresRepository) Insert(ctx context.Context, u URL) (URL, error) {
	row := r.pool.QueryRow(ctx, `
		INSERT INTO urls (id, short_key, long_url)
		VALUES ($1, $2, $3)
		ON CONFLICT ((md5(long_url))) DO NOTHING
		RETURNING `+columns,
		u.ID, u.Key, u.LongURL)
	out, err := scanURL(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return URL{}, ErrDuplicate
	}
	return out, err
}

func (r *PostgresRepository) queryOne(ctx context.Context, sql string, args ...any) (URL, error) {
	u, err := scanURL(r.pool.QueryRow(ctx, sql, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return URL{}, ErrNotFound
	}
	return u, err
}

func scanURL(row pgx.Row) (URL, error) {
	var u URL
	err := row.Scan(&u.ID, &u.Key, &u.LongURL, &u.CreatedAt)
	return u, err
}
