package databaseprobe

import (
	"context"
	"database/sql"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	_ "github.com/lib/pq"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
)

// Status verifies a real PostgreSQL connection with a read-only SELECT 1.
// It deliberately excludes credentials and raw driver errors from the API.
type Status struct {
	State     string    `json:"state"`
	Method    string    `json:"method"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
}

type Probe struct {
	connectionString string
	mu               sync.RWMutex
	status           Status
	query            func(context.Context) error
}

func New(cfg config.Config) *Probe {
	state := "not_configured"
	connectionString := ""
	if cfg.Database.Host != "" && cfg.Database.Name != "" && cfg.Database.User != "" && cfg.Database.Password != "" {
		state = "checking"
		connectionString = buildConnectionString(cfg)
	}
	return &Probe{
		connectionString: connectionString,
		status:           Status{State: state, Method: "select_1"},
	}
}

func buildConnectionString(cfg config.Config) string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.Database.User, cfg.Database.Password),
		Host:   net.JoinHostPort(cfg.Database.Host, strconv.Itoa(cfg.Database.Port)),
		Path:   cfg.Database.Name,
	}
	query := url.Values{}
	query.Set("sslmode", cfg.Database.SSLMode)
	query.Set("connect_timeout", "3")
	u.RawQuery = query.Encode()
	return u.String()
}

func (p *Probe) Run(ctx context.Context) {
	if p.connectionString == "" {
		return
	}
	for {
		p.check(ctx)
		timer := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (p *Probe) check(ctx context.Context) {
	checkCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var err error
	if p.query != nil {
		err = p.query(checkCtx)
	} else {
		err = p.selectOne(checkCtx)
	}
	state := "connected"
	if err != nil {
		state = "unavailable"
	}
	p.mu.Lock()
	p.status = Status{State: state, Method: "select_1", CheckedAt: time.Now().UTC()}
	p.mu.Unlock()
}

func (p *Probe) selectOne(ctx context.Context) error {
	db, err := sql.Open("postgres", p.connectionString)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	var result int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&result); err != nil {
		return err
	}
	if result != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (p *Probe) Status() Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.status
}
