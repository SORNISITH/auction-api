package auctionapi

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	guardapi "github.com/SORNISITH/guard-api"
	"github.com/gin-gonic/gin"
)

// View [Public]: an auction as one visitor may see it, without the IDs of other people.
type View struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Image        string    `json:"image"`
	Link         string    `json:"link"`
	StartCents   int64     `json:"start_cents"`
	StepCents    int64     `json:"step_cents"`
	ReserveCents int64     `json:"reserve_cents,omitempty"` // for the seller only
	Reserve      string    `json:"reserve"`                 // "" none | "open" not reached yet | "met"
	PriceCents   int64     `json:"price_cents"`
	NextCents    int64     `json:"next_cents"`
	Bids         int64     `json:"bids"`
	StartsAt     int64     `json:"starts_at"`
	EndsAt       int64     `json:"ends_at"`
	Status       string    `json:"status"` // also "ended": over, the result comes in a minute
	Until        int64     `json:"until,omitempty"`
	Note         string    `json:"note,omitempty"`
	Mine         bool      `json:"mine"`            // this visitor sells it
	Leading      bool      `json:"leading"`         // this visitor has the highest bid
	Now          int64     `json:"now"`             // clock of the server
	Extra        int64     `json:"extra,omitempty"` // minutes that a late bid adds, only for one open auction
	History      []BidView `json:"history,omitempty"`
}

// BidView [Public]: a bid without the person.
type BidView struct {
	Who   string `json:"who"` // "Bidder 2"
	Mine  bool   `json:"mine"`
	Cents int64  `json:"cents"`
	At    int64  `json:"at"`
}

// view [Private]: hides what this visitor may not see.
func view(a Auction, userID string) View {
	now := time.Now().UnixMilli()
	v := View{ID: a.ID, Title: a.Title, Image: a.Image, Link: a.Link, StartCents: a.StartCents, StepCents: a.StepCents, PriceCents: a.PriceCents, NextCents: a.Next(), Bids: a.Bids,
		StartsAt: a.StartsAt, EndsAt: a.EndsAt, Status: a.Status, Mine: userID != "" && userID == a.SellerID, Leading: userID != "" && userID == a.WinnerID, Now: now}
	if a.ReserveCents > 0 {
		v.Reserve = "open"
		if a.PriceCents >= a.ReserveCents {
			v.Reserve = "met"
		}
	}
	if a.Status == Open && a.EndsAt <= now {
		v.Status = "ended"
	}
	if v.Mine || v.Leading {
		v.Until, v.Note = a.Until, a.Note
	}
	if v.Mine {
		v.ReserveCents = a.ReserveCents
	}
	return v
}

// mount [Private]: adds the routes.
func (m *Module) mount() {
	c := m.config
	r := c.Router.Group(c.Prefix)
	r.GET("", m.handleList)
	r.GET("/:id", m.handleOne)
	user := r.Group("", c.Auth.RequireAuth())
	user.GET("/mine", m.handleMine)
	user.POST("/:id/bids", guardapi.Limit(60, 20), m.handleBid)
	seller := user.Group("")
	if c.Seller != nil {
		seller.Use(c.Seller)
	}
	seller.GET("/items", m.handleItems)
	seller.POST("", guardapi.Limit(30, 30), m.handleCreate)
	user.POST("/:id/answer", m.handleAnswer)
	user.POST("/:id/cancel", m.handleCancel)
	if c.Admin != nil {
		admin := user.Group("/admin", c.Admin)
		admin.GET("", m.handleAll)
		admin.POST("/:id/cancel", m.handleAdminCancel)
	}
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	c.Header("Cache-Control", "no-store")
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(refused.Status, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("auction-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	default:
		c.JSON(http.StatusOK, value)
	}
}

// one [Private]: answers with one auction.
func (m *Module) one(c *gin.Context, a Auction, err error) { m.answer(c, view(a, m.userID(c)), err) }

// views [Private]: hides the IDs in a list.
func (m *Module) views(c *gin.Context, all []Auction) []View {
	out, id := make([]View, len(all)), m.userID(c)
	for i, a := range all {
		out[i] = view(a, id)
	}
	return out
}

// body [Private]: reads the JSON body, or answers 400.
func body(c *gin.Context, into any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if err := c.ShouldBindJSON(into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return false
	}
	return true
}

// userID [Private]: returns the signed-in user.
func (m *Module) userID(c *gin.Context) string {
	user, _ := m.config.Auth.CurrentUser(c)
	return user.ID
}

// handleList [Route]: GET /api/auctions?after=ID
func (m *Module) handleList(c *gin.Context) {
	all, err := m.Auctions(c.Request.Context(), c.Query("after"))
	m.answer(c, m.views(c, all), err)
}

// handleOne [Route]: GET /api/auctions/:id
func (m *Module) handleOne(c *gin.Context) {
	a, err := m.Auction(c.Request.Context(), c.Param("id"))
	if err == nil && a.SellerID != m.userID(c) {
		if hidden, failed := m.hidden(c.Request.Context(), a); failed != nil {
			err = failed
		} else if hidden {
			err = &Error{404, "this auction does not exist"}
		}
	}
	if err != nil {
		m.answer(c, nil, err)
		return
	}
	bids, err := m.Bids(c.Request.Context(), a.ID)
	id := m.userID(c)
	v, names := view(a, id), map[string]string{}
	for i := len(bids) - 1; i >= 0; i-- { // the first bidder is number 1
		if names[bids[i].UserID] == "" {
			names[bids[i].UserID] = fmt.Sprintf("Bidder %d", len(names)+1)
		}
	}
	if a.Status == Open {
		v.Extra = int64(m.config.ExtraTime / time.Minute)
	}
	for _, b := range bids {
		v.History = append(v.History, BidView{names[b.UserID], id != "" && b.UserID == id, b.Cents, b.CreatedAt})
	}
	m.answer(c, v, err)
}

// handleMine [Route]: GET /api/auctions/mine
func (m *Module) handleMine(c *gin.Context) {
	selling, err1 := m.Selling(c.Request.Context(), m.userID(c))
	bidding, err2 := m.Bidding(c.Request.Context(), m.userID(c))
	m.answer(c, gin.H{"selling": m.views(c, selling), "bidding": m.views(c, bidding)}, errors.Join(err1, err2))
}

// handleItems [Route]: GET /api/auctions/items
func (m *Module) handleItems(c *gin.Context) {
	items, err := m.config.Items(c.Request.Context(), m.userID(c), "")
	m.answer(c, items, err)
}

// handleCreate [Route]: POST /api/auctions
func (m *Module) handleCreate(c *gin.Context) {
	var in NewAuction
	if body(c, &in) {
		in.SellerID = m.userID(c)
		a, err := m.Create(c.Request.Context(), in)
		m.one(c, a, err)
	}
}

// handleBid [Route]: POST /api/auctions/:id/bids
func (m *Module) handleBid(c *gin.Context) {
	var in struct{ Cents int64 }
	if body(c, &in) {
		a, err := m.Bid(c.Request.Context(), c.Param("id"), m.userID(c), in.Cents)
		m.one(c, a, err)
	}
}

// handleAnswer [Route]: POST /api/auctions/:id/answer
func (m *Module) handleAnswer(c *gin.Context) {
	var in struct {
		Accept bool
		Note   string
	}
	if body(c, &in) {
		a, err := m.Answer(c.Request.Context(), c.Param("id"), m.userID(c), in.Accept, in.Note)
		m.one(c, a, err)
	}
}

// handleCancel [Route]: POST /api/auctions/:id/cancel
func (m *Module) handleCancel(c *gin.Context) {
	a, err := Auction{}, error(&Error{http.StatusUnauthorized, "sign in first"})
	if id := m.userID(c); id != "" { // Cancel with "" is for the staff
		a, err = m.Cancel(c.Request.Context(), c.Param("id"), id)
	}
	m.one(c, a, err)
}

// handleAll [Route]: GET /api/auctions/admin?status=won
func (m *Module) handleAll(c *gin.Context) {
	all, err := m.All(c.Request.Context(), c.Query("status"))
	m.answer(c, all, err)
}

// handleAdminCancel [Route]: POST /api/auctions/admin/:id/cancel
func (m *Module) handleAdminCancel(c *gin.Context) {
	a, err := m.Cancel(c.Request.Context(), c.Param("id"), "")
	m.one(c, a, err)
}
