package leaderboard

import (
	"context"
	"math"
	"net/http"

	"github.com/omni/ride/internal/platform/db"
	"github.com/omni/ride/internal/platform/httpx"
)

const Size = 10

type RankedRow struct {
	UserID        string
	Name          string
	Amount        float64
	Place         int
	PreviousPlace *int
}

type Entry struct {
	Rank   int     `json:"rank"`
	Name   string  `json:"name"`
	Amount float64 `json:"amount"`
	IsYou  bool    `json:"isYou"`
	Change *int    `json:"change"`
}

type Standing struct {
	Rank     int      `json:"rank"`
	Amount   float64  `json:"amount"`
	Change   *int     `json:"change"`
	BehindBy *float64 `json:"behindBy"`
}

type Board struct {
	Date *string   `json:"date"`
	Top  []Entry   `json:"top"`
	Me   *Entry    `json:"me"`
	You  *Standing `json:"you"`
}

func roundToPaise(v float64) float64 { return math.Round(v*100) / 100 }

// Build splits ranked rows into the top list and the viewer's own entry.
func Build(date *string, rows []RankedRow, userID string, nextBetter *float64) Board {
	entries := make([]Entry, len(rows))
	var yours *Entry
	for i, row := range rows {
		e := Entry{Rank: row.Place, Name: row.Name, Amount: row.Amount, IsYou: row.UserID == userID}
		if row.PreviousPlace != nil {
			change := *row.PreviousPlace - row.Place
			e.Change = &change
		}
		entries[i] = e
		if e.IsYou {
			yours = &entries[i]
		}
	}

	board := Board{Date: date, Top: []Entry{}}
	for _, e := range entries {
		if e.Rank <= Size {
			board.Top = append(board.Top, e)
		}
	}
	if yours == nil {
		return board
	}
	if yours.Rank > Size {
		board.Me = yours
	}
	st := &Standing{Rank: yours.Rank, Amount: yours.Amount, Change: yours.Change}
	if nextBetter != nil {
		behind := roundToPaise(*nextBetter - yours.Amount)
		st.BehindBy = &behind
	}
	board.You = st
	return board
}

type Service struct{ pool *db.Pool }

func New(pool *db.Pool) *Service { return &Service{pool: pool} }

func (s *Service) Get(ctx context.Context, userID string) (*Board, error) {
	rows, err := s.pool.Query(ctx, `
		WITH latest AS (
			SELECT earning_date AS day FROM driver_daily_earnings ORDER BY updated_at DESC, earning_date DESC LIMIT 1
		),
		prior AS (
			SELECT max(earning_date) AS day FROM driver_daily_earnings WHERE earning_date < (SELECT day FROM latest)
		),
		ranked AS (
			SELECT e.driver_id, e.earning_date, p.user_id, p.full_name, e.amount::float8 AS amount,
				rank() OVER (PARTITION BY e.earning_date ORDER BY e.amount DESC)::int AS place
			FROM driver_daily_earnings e JOIN driver_profiles p ON p.id = e.driver_id
			WHERE e.earning_date IN ((SELECT day FROM latest), (SELECT day FROM prior))
		)
		SELECT cur.user_id, cur.full_name, cur.amount, cur.earning_date::text, cur.place, prev.place
		FROM ranked cur
		LEFT JOIN ranked prev ON prev.driver_id = cur.driver_id AND prev.earning_date = (SELECT day FROM prior)
		WHERE cur.earning_date = (SELECT day FROM latest) AND (cur.place <= $1 OR cur.user_id = $2)
		ORDER BY cur.place, cur.full_name`, Size, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var day *string
	var ranked []RankedRow
	for rows.Next() {
		var r RankedRow
		var d string
		if err := rows.Scan(&r.UserID, &r.Name, &r.Amount, &d, &r.Place, &r.PreviousPlace); err != nil {
			return nil, err
		}
		day = &d
		ranked = append(ranked, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var nextBetter *float64
	if day != nil {
		for _, r := range ranked {
			if r.UserID == userID && r.Place > 1 {
				if err := s.pool.QueryRow(ctx,
					`SELECT min(amount)::float8 FROM driver_daily_earnings WHERE earning_date = $1::date AND amount > $2`,
					*day, r.Amount).Scan(&nextBetter); err != nil {
					return nil, err
				}
			}
		}
	}
	board := Build(day, ranked, userID, nextBetter)
	return &board, nil
}

func (s *Service) Handle(w http.ResponseWriter, r *http.Request) {
	board, err := s.Get(r.Context(), httpx.MustUser(r).ID)
	if err != nil {
		httpx.WriteErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, board)
}
