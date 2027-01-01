// Package auctionapi:
//
//	auctions := auctionapi.New(auctionapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Items: items, Admin: perms.Require("auctions", "manage")})
//	err := auctions.Init()
//	jobs.Every("auctions", time.Minute, auctions.Finish)
//
// Routes: GET /api/auctions  /api/auctions/:id  POST /api/auctions/:id/bids  /api/auctions/mine  /api/auctions/items
// Custom: Config{AskSeller: true, BuyTime: 48 * time.Hour, OnOutbid: tell, OnChange: tell, UI: auctionui.New(auctionui.Config{})}
package auctionapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

// States of an auction.
const (
	Open      = "open"      // people can bid
	Decide    = "decide"    // over, the seller accepts or refuses the highest bid
	Won       = "won"       // the winner has to buy
	Sold      = "sold"      // the winner has bought
	Unsold    = "unsold"    // nobody made a bid
	Rejected  = "rejected"  // the seller refused, or gave no answer
	Expired   = "expired"   // the winner did not buy in time
	Cancelled = "cancelled" // stopped by the seller or the staff
)

const maxCents = 1_000_000_000_000

// Item [Public]: something that a user may sell.
type Item struct {
	ID    string `json:"id"` // of your own table: a product or variant
	Title string `json:"title"`
	Image string `json:"image"`
	Link  string `json:"link"` // page with the details
}

// Auction [Public]: one thing that people bid on; times in milliseconds.
type Auction struct {
	ID           string `json:"id" db:"id,key,size=40"`
	Item         string `json:"item" db:"item,size=100,index"`
	SellerID     string `json:"seller_id" db:"seller_id,size=191,index"`
	Title        string `json:"title" db:"title,size=400"`
	Image        string `json:"image" db:"image,size=1000"`
	Link         string `json:"link" db:"link,size=1000"`
	StartCents   int64  `json:"start_cents" db:"start_cents"`     // the first bid
	ReserveCents int64  `json:"reserve_cents" db:"reserve_cents"` // secret lowest price of the seller, 0 = none
	StepCents    int64  `json:"step_cents" db:"step_cents"`       // the next bid is this much higher
	PriceCents   int64  `json:"price_cents" db:"price_cents"`     // highest bid, 0 = none
	Bids         int64  `json:"bids" db:"bids"`
	WinnerID     string `json:"winner_id" db:"winner_id,size=191,index"` // has the highest bid
	StartsAt     int64  `json:"starts_at" db:"starts_at"`
	EndsAt       int64  `json:"ends_at" db:"ends_at,index"`
	Status       string `json:"status" db:"status,size=20,index"`
	Until        int64  `json:"until" db:"until_at"` // last moment for Decide and Won
	Note         string `json:"note" db:"note,size=1000"`
	CreatedAt    int64  `json:"created_at" db:"created_at"`
}

// Next [Public]: returns the lowest next bid.
func (a Auction) Next() int64 {
	if a.Bids == 0 {
		return a.StartCents
	}
	return a.PriceCents + a.StepCents
}

// Bid [Public]: one offer.
type Bid struct {
	ID        string `db:"id,key,size=40"`
	Auction   string `db:"auction_id,size=40,index"`
	UserID    string `db:"user_id,size=191,index"`
	Cents     int64  `db:"cents"`
	CreatedAt int64  `db:"created_at"`
}

// NewAuction [Public]: what a seller sends.
type NewAuction struct {
	Item         string `json:"item"`
	StartCents   int64  `json:"start_cents"`
	ReserveCents int64  `json:"reserve_cents"`
	StepCents    int64  `json:"step_cents"` // 100 (default)
	StartsAt     int64  `json:"starts_at"`  // 0 = now
	EndsAt       int64  `json:"ends_at"`
	SellerID     string `json:"-"`
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router      gin.IRouter                                                  // r, or nil -> no routes
	Auth        authapi.Authenticator                                        // required with Router
	DB          *sql.DB                                                      // required
	Dialect     string                                                       // "sqlite" (default) | "postgres" | "mysql"
	TablePrefix string                                                       // "nz_auction_" (default)
	Prefix      string                                                       // "/api/auctions" (default)
	Currency    string                                                       // "USD" (default), prices in cents; "KHR" in riel
	Items       func(ctx context.Context, userID, id string) ([]Item, error) // required: the things this user may sell, or only the one with the ID
	Seller      gin.HandlerFunc                                              // perms.Require("products", "sell"); nil -> every signed-in user may sell
	Admin       gin.HandlerFunc                                              // perms.Require("auctions", "manage"); nil -> no admin routes
	Reserve     func(ctx context.Context, tx *sql.Tx, item string) error     // take one from the stock at the start; an *Error stops it
	Release     func(ctx context.Context, tx *sql.Tx, item string) error     // put it back, the auction ended without a sale
	AskSeller   bool                                                         // true -> the seller accepts every winner; false -> only below ReserveCents
	MaxTime     time.Duration                                                // 30 * 24 * time.Hour (default), how far ahead an auction may end
	DecideTime  time.Duration                                                // 72 * time.Hour (default), for the seller
	BuyTime     time.Duration                                                // 72 * time.Hour (default), for the winner
	ExtraTime   time.Duration                                                // 0 (default) = off; 2 * time.Minute: a bid in the last 2 minutes moves the end to 2 minutes later
	SecondBid   bool                                                         // true -> when the winner does not buy, the second bidder gets the item for the own bid, once
	Hidden      func(ctx context.Context, auction Auction) (bool, error)     // true -> nobody sees it or bids on it, only its seller and the Admin; nil -> none
	OnChange    func(ctx context.Context, auction Auction)                   // new, over, won, expired: send a message
	OnOutbid    func(ctx context.Context, auction Auction, userID string)    // this user had the highest bid until now
	UI          Frontend                                                     // auctionui.New(auctionui.Config{})
	Logger      *slog.Logger                                                 // slog.Default() (default)
}

// Frontend [Interface]: pages of the auctions.
type Frontend interface {
	Mount(router gin.IRouter, api, currency string) error
}

// Module [Public]: auctions and bids.
type Module struct {
	config   Config
	auctions dbtable.Table[Auction]
	bids     dbtable.Table[Bid]
}

// Error [Public]: a message for the visitor.
type Error struct {
	Status  int // 400, 404 or 409
	Message string
}

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

// New [Public]: creates the module.
func New(config Config) *Module {
	for value, fallback := range map[*string]string{&config.Dialect: "sqlite", &config.TablePrefix: "nz_auction_", &config.Prefix: "/api/auctions", &config.Currency: "USD"} {
		if *value == "" {
			*value = fallback
		}
	}
	for value, fallback := range map[*time.Duration]time.Duration{&config.MaxTime: 30 * 24 * time.Hour, &config.DecideTime: 72 * time.Hour, &config.BuyTime: 72 * time.Hour} {
		if *value == 0 {
			*value = fallback
		}
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{
		config:   config,
		auctions: dbtable.Table[Auction]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "auctions"},
		bids:     dbtable.Table[Bid]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "bids"},
	}
}

// Init [Public]: checks the config, creates the tables and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil || c.Items == nil || c.Router != nil && c.Auth == nil {
		return errors.New("auction-api: DB and Items are required, and Auth with Router")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.auctions.Sync(ctx), m.bids.Sync(ctx)); err != nil {
		return fmt.Errorf("auction-api: %w", err)
	}
	if c.Router == nil {
		return nil
	}
	m.mount()
	if c.UI != nil {
		return c.UI.Mount(c.Router, c.Prefix, c.Currency)
	}
	return nil
}

// Create [Public]: starts an auction for an item of the seller.
func (m *Module) Create(ctx context.Context, in NewAuction) (Auction, error) {
	now := time.Now()
	if in.StepCents == 0 {
		in.StepCents = 100
	}
	if in.StartsAt < now.UnixMilli() {
		in.StartsAt = now.UnixMilli()
	}
	if in.StartCents < 1 || in.StartCents > maxCents || in.StepCents < 1 || in.StepCents > maxCents || in.ReserveCents < 0 || in.ReserveCents > maxCents {
		return Auction{}, &Error{400, "wrong price"}
	}
	if in.EndsAt <= in.StartsAt || in.EndsAt > now.Add(m.config.MaxTime).UnixMilli() {
		return Auction{}, &Error{400, "the end must be after the start, and not too far away"}
	}
	items, err := m.config.Items(ctx, in.SellerID, in.Item)
	if err != nil {
		return Auction{}, err
	}
	if in.SellerID == "" || in.Item == "" || len(items) != 1 || items[0].ID != in.Item {
		return Auction{}, &Error{404, "you cannot sell this item"}
	}
	a := Auction{ID: strings.ToLower(rand.Text()), Item: in.Item, SellerID: in.SellerID, Title: items[0].Title, Image: items[0].Image, Link: items[0].Link,
		StartCents: in.StartCents, ReserveCents: in.ReserveCents, StepCents: in.StepCents, StartsAt: in.StartsAt, EndsAt: in.EndsAt, Status: Open, CreatedAt: now.UnixMilli()}
	err = dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		if m.config.Reserve != nil {
			if err := m.config.Reserve(ctx, tx, a.Item); err != nil {
				return err
			}
		}
		return m.auctions.In(tx).Insert(ctx, a)
	})
	if err != nil {
		return Auction{}, err
	}
	m.changed(ctx, a)
	return a, nil
}

// changed [Private]: tells the app.
func (m *Module) changed(ctx context.Context, a Auction) {
	if m.config.OnChange != nil {
		m.config.OnChange(context.WithoutCancel(ctx), a)
	}
}

// Auction [Public]: returns one auction.
func (m *Module) Auction(ctx context.Context, id string) (Auction, error) {
	found, err := m.auctions.Find(ctx, "WHERE id = ?", id)
	if err != nil {
		return Auction{}, err
	}
	if len(found) == 0 {
		return Auction{}, &Error{404, "this auction does not exist"}
	}
	return found[0], nil
}

// Auctions [Public]: returns the open auctions, the next to end first, 100 at most; after = the last one of the page before.
func (m *Module) Auctions(ctx context.Context, after string) ([]Auction, error) {
	from, id := time.Now().UnixMilli(), ""
	if after != "" {
		last, err := m.Auction(ctx, after)
		if err != nil {
			return nil, err
		}
		from, id = max(from, last.EndsAt), last.ID
	}
	shown := []Auction{}
	for { // a page full of hidden ones is not the end
		found, err := m.auctions.Find(ctx, "WHERE status = ? AND (ends_at > ? OR ends_at = ? AND id > ?) ORDER BY ends_at, id LIMIT 100", Open, from, from, id)
		if err != nil {
			return nil, err
		}
		for _, a := range found {
			hidden, err := m.hidden(ctx, a)
			if err != nil {
				return nil, err
			}
			if !hidden {
				shown = append(shown, a)
			}
			if len(shown) == 100 {
				return shown, nil
			}
		}
		if len(found) < 100 {
			return shown, nil
		}
		from, id = found[99].EndsAt, found[99].ID
	}
}

// hidden [Private]: tells if Config.Hidden hides an auction.
func (m *Module) hidden(ctx context.Context, a Auction) (bool, error) {
	if m.config.Hidden == nil {
		return false, nil
	}
	return m.config.Hidden(ctx, a)
}

// Bids [Public]: returns the bids, the highest first, 100 at most.
func (m *Module) Bids(ctx context.Context, id string) ([]Bid, error) {
	return m.bids.Find(ctx, "WHERE auction_id = ? ORDER BY cents DESC LIMIT 100", id)
}

// Selling [Public]: returns the auctions of a seller, newest first, 200 at most.
func (m *Module) Selling(ctx context.Context, userID string) ([]Auction, error) {
	return m.auctions.Find(ctx, "WHERE seller_id = ? ORDER BY created_at DESC, id LIMIT 200", userID)
}

// Bidding [Public]: returns the auctions where a user made a bid, newest first, 200 at most.
func (m *Module) Bidding(ctx context.Context, userID string) ([]Auction, error) {
	return m.auctions.Find(ctx, "WHERE id IN (SELECT auction_id FROM "+m.bids.Name+" WHERE user_id = ?) ORDER BY created_at DESC, id LIMIT 200", userID)
}

// All [Public]: returns the newest auctions with a status, "" = all, 200 at most.
func (m *Module) All(ctx context.Context, status string) ([]Auction, error) {
	return m.auctions.Find(ctx, "WHERE status = ? OR ? = '' ORDER BY created_at DESC, id LIMIT 200", status, status)
}

// Bid [Public]: makes a bid; it cannot be taken back.
func (m *Module) Bid(ctx context.Context, id, userID string, cents int64) (Auction, error) {
	now := time.Now().UnixMilli()
	a, err := m.Auction(ctx, id)
	hidden := false
	if err == nil {
		hidden, err = m.hidden(ctx, a)
	}
	switch {
	case err != nil:
		return a, err
	case hidden:
		return Auction{}, &Error{404, "this auction does not exist"}
	case a.Status != Open || a.EndsAt <= now:
		return a, &Error{409, "this auction is over"}
	case a.StartsAt > now:
		return a, &Error{409, "this auction did not start yet"}
	case userID == "" || userID == a.SellerID:
		return a, &Error{409, "you cannot bid on your own item"}
	case userID == a.WinnerID:
		return a, &Error{409, "you have the highest bid already"}
	case cents < a.Next():
		return a, &Error{409, "somebody was faster, the next bid is higher"}
	case cents > maxCents:
		return a, &Error{400, "wrong price"}
	}
	before := a
	a.PriceCents, a.WinnerID, a.Bids = cents, userID, a.Bids+1
	a.EndsAt = max(a.EndsAt, now+m.config.ExtraTime.Milliseconds())
	err = dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		// The number of bids is the version: two bids at the same moment cannot both win.
		n, err := m.auctions.In(tx).Exec(ctx, "UPDATE {t} SET price_cents = ?, winner_id = ?, bids = ?, ends_at = ? WHERE id = ? AND status = ? AND bids = ? AND ends_at > ?", a.PriceCents, a.WinnerID, a.Bids, a.EndsAt, id, Open, before.Bids, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if n == 0 {
			return &Error{409, "somebody was faster, look at the new price"}
		}
		return m.bids.In(tx).Insert(ctx, Bid{strings.ToLower(rand.Text()), id, userID, cents, now})
	})
	if err != nil {
		return before, err
	}
	if before.WinnerID != "" && m.config.OnOutbid != nil {
		m.config.OnOutbid(context.WithoutCancel(ctx), a, before.WinnerID)
	}
	return a, nil
}

// move [Private]: changes the status if nobody changed the auction since it was read, and gives the item back when it is not sold.
func (m *Module) move(ctx context.Context, a Auction, status, note string) (Auction, error) {
	return m.moveTo(ctx, a, a.WinnerID, a.PriceCents, status, note)
}

// moveTo [Private]: like move, also with another winner and price.
func (m *Module) moveTo(ctx context.Context, a Auction, winner string, cents int64, status, note string) (Auction, error) {
	old := a
	a.WinnerID, a.PriceCents = winner, cents
	a.Status, a.Note, a.Until = status, note, 0
	switch status {
	case Decide:
		a.Until = time.Now().Add(m.config.DecideTime).UnixMilli()
	case Won:
		a.Until = time.Now().Add(m.config.BuyTime).UnixMilli()
	}
	err := dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		n, err := m.auctions.In(tx).Exec(ctx, "UPDATE {t} SET status = ?, note = ?, until_at = ?, winner_id = ?, price_cents = ? WHERE id = ? AND status = ? AND bids = ? AND until_at = ?", a.Status, a.Note, a.Until, a.WinnerID, a.PriceCents, a.ID, old.Status, old.Bids, old.Until)
		if err != nil {
			return err
		}
		if n == 0 {
			return &Error{409, "the auction changed, look again"}
		}
		if status == Decide || status == Won || m.config.Release == nil {
			return nil
		}
		return m.config.Release(ctx, tx, a.Item)
	})
	if err != nil {
		return old, err
	}
	m.changed(ctx, a)
	return a, nil
}

// Finish [Public]: ends the auctions whose time is over; run it every minute with job-api.
func (m *Module) Finish(ctx context.Context) error {
	now := time.Now().UnixMilli()
	over, err := m.auctions.Find(ctx, "WHERE status = ? AND ends_at <= ? OR status IN (?, ?) AND until_at <= ? ORDER BY ends_at LIMIT 500", Open, now, Decide, Won, now)
	for _, a := range over {
		status, winner, cents := Won, a.WinnerID, a.PriceCents
		if a.Status == Won && m.config.SecondBid {
			second, e := m.second(ctx, a)
			if e != nil {
				err = errors.Join(err, e)
				continue
			}
			if second.UserID != "" {
				winner, cents = second.UserID, second.Cents
			}
		}
		switch {
		case a.Status == Decide:
			status = Rejected
		case a.Status == Won && winner == a.WinnerID:
			status = Expired
		case a.Bids == 0:
			status = Unsold
		case m.config.AskSeller || cents < a.ReserveCents:
			status = Decide
		}
		_, e := m.moveTo(ctx, a, winner, cents, status, "")
		var changed *Error
		if !errors.As(e, &changed) { // another server did it, or a last bid came in: again next time
			err = errors.Join(err, e)
		}
	}
	return err
}

// second [Private]: the highest bid of another person when the first winner did not buy, empty when the second one had the chance already.
func (m *Module) second(ctx context.Context, a Auction) (Bid, error) {
	best, err := m.bids.Find(ctx, "WHERE auction_id = ? ORDER BY cents DESC LIMIT 1", a.ID)
	if err != nil || len(best) == 0 || best[0].Cents != a.PriceCents {
		return Bid{}, err
	}
	next, err := m.bids.Find(ctx, "WHERE auction_id = ? AND user_id <> ? AND user_id <> '' ORDER BY cents DESC LIMIT 1", a.ID, a.WinnerID)
	if err != nil || len(next) == 0 {
		return Bid{}, err
	}
	return next[0], nil
}

// Answer [Public]: the seller accepts or refuses the highest bid.
func (m *Module) Answer(ctx context.Context, id, userID string, accept bool, note string) (Auction, error) {
	a, err := m.Auction(ctx, id)
	if err != nil {
		return a, err
	}
	if userID == "" || a.SellerID != userID {
		return Auction{}, &Error{404, "this auction does not exist"}
	}
	if a.Status != Decide {
		return a, &Error{409, "there is nothing to decide"}
	}
	if utf8.RuneCountInString(note) > 1000 {
		return a, &Error{400, "note: 1000 characters at most"}
	}
	if accept {
		return m.move(ctx, a, Won, note)
	}
	return m.move(ctx, a, Rejected, note)
}

// Cancel [Public]: stops an auction; the seller only before the first bid, userID "" = the staff also later.
func (m *Module) Cancel(ctx context.Context, id, userID string) (Auction, error) {
	a, err := m.Auction(ctx, id)
	if err != nil {
		return a, err
	}
	if userID != "" && a.SellerID != userID {
		return Auction{}, &Error{404, "this auction does not exist"}
	}
	if a.Status != Open && a.Status != Decide && a.Status != Won || userID != "" && (a.Status != Open || a.Bids > 0) {
		return a, &Error{409, "this auction cannot be stopped any more"}
	}
	return m.move(ctx, a, Cancelled, "")
}

// ToBuy [Public]: returns the auction if this user won it and can still buy.
func (m *Module) ToBuy(ctx context.Context, id, userID string) (Auction, error) {
	a, err := m.Auction(ctx, id)
	if err != nil {
		return a, err
	}
	if userID == "" || a.WinnerID != userID || a.Status != Won || a.Until <= time.Now().UnixMilli() {
		return Auction{}, &Error{409, "you cannot buy this item"}
	}
	return a, nil
}

// Bought [Public]: marks a won auction as sold, inside the transaction of your order.
func (m *Module) Bought(ctx context.Context, tx *sql.Tx, id, userID string) error {
	n, err := m.auctions.In(tx).Exec(ctx, "UPDATE {t} SET status = ?, until_at = 0 WHERE id = ? AND winner_id = ? AND status = ? AND until_at > ?", Sold, id, userID, Won, time.Now().UnixMilli())
	if err == nil && n == 0 {
		return &Error{409, "you cannot buy this item"}
	}
	return err
}

// DeleteUser [Public]: removes a user from old auctions and bids; refused while an auction of this user is not finished.
func (m *Module) DeleteUser(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	busy, err := m.auctions.Find(ctx, "WHERE (seller_id = ? OR winner_id = ?) AND status IN (?, ?, ?) LIMIT 1", userID, userID, Open, Decide, Won)
	if err != nil {
		return err
	}
	if len(busy) > 0 {
		return &Error{409, "finish your auctions first: " + busy[0].Title}
	}
	return dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		_, err1 := m.auctions.In(tx).Exec(ctx, "UPDATE {t} SET seller_id = '' WHERE seller_id = ?", userID)
		_, err2 := m.auctions.In(tx).Exec(ctx, "UPDATE {t} SET winner_id = '' WHERE winner_id = ?", userID)
		_, err3 := m.bids.In(tx).Exec(ctx, "UPDATE {t} SET user_id = '' WHERE user_id = ?", userID)
		return errors.Join(err1, err2, err3)
	})
}
