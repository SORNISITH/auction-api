package auctionapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbconnector "github.com/SORNISITH/db-connector"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

type testAuth struct{}

func (testAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id}, id != ""
}

func (testAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }

func (a testAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

func call(t *testing.T, r http.Handler, user, method, path, body string, status int, into any) string {
	t.Helper()
	q := httptest.NewRequest(method, path, strings.NewReader(body))
	q.Header.Set("X-User", user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if w.Code != status {
		t.Fatalf("%s %s %s: %d, want %d: %s", user, method, path, w.Code, status, w.Body)
	}
	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatal(err, w.Body)
		}
	}
	return w.Body.String()
}

func TestAuctions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, []string{"auctions", "bids"}, func(t *testing.T, db *sql.DB, dialect, table string) {
		ctx, r, stock, outbid := t.Context(), gin.New(), 5, make(chan string, 100)
		m := New(Config{Router: r, Auth: testAuth{}, DB: db, Dialect: dialect, TablePrefix: table, Admin: onlyBoss,
			Items: func(_ context.Context, userID, id string) ([]Item, error) {
				if userID != "ann" || id != "" && id != "lamp" {
					return nil, nil
				}
				return []Item{{ID: "lamp", Title: "Old lamp"}}, nil
			},
			Reserve: func(context.Context, *sql.Tx, string) error {
				if stock == 0 {
					return &Error{409, "sold out"}
				}
				stock--
				return nil
			},
			Release:  func(context.Context, *sql.Tx, string) error { stock++; return nil },
			OnOutbid: func(_ context.Context, _ Auction, userID string) { outbid <- userID },
		})
		for range 2 {
			if err := New(Config{DB: db, Dialect: dialect, TablePrefix: table, Items: m.config.Items}).Init(); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		open := func(reserve int64) View {
			t.Helper()
			var v View
			call(t, r, "ann", "POST", "/api/auctions", fmt.Sprintf(`{"item":"lamp","start_cents":500,"reserve_cents":%d,"step_cents":100,"ends_at":%d}`, reserve, time.Now().Add(time.Hour).UnixMilli()), 200, &v)
			return v
		}
		over := func(id, column string) {
			t.Helper()
			if _, err := m.auctions.Exec(ctx, "UPDATE {t} SET "+column+" = 1 WHERE id = ?", id); err != nil {
				t.Fatal(err)
			}
			if err := m.Finish(ctx); err != nil {
				t.Fatal(err)
			}
		}
		status := func(id, want string) {
			t.Helper()
			if a, err := m.Auction(ctx, id); err != nil || a.Status != want {
				t.Fatal(a.Status, "want", want, err)
			}
		}
		call(t, r, "eve", "POST", "/api/auctions", fmt.Sprintf(`{"item":"lamp","start_cents":500,"ends_at":%d}`, time.Now().Add(time.Hour).UnixMilli()), 404, nil)
		for _, wrong := range []string{`{"item":"lamp","start_cents":0,"ends_at":99999999999999}`, `{"item":"lamp","start_cents":5,"ends_at":5}`, `{"item":"lamp","start_cents":5,"ends_at":99999999999999}`, `{"item":"lamp","start_cents":5,"step_cents":-1,"ends_at":99999999999999}`} {
			call(t, r, "ann", "POST", "/api/auctions", wrong, 400, nil)
		}

		// Reserve reached: won, then bought.
		a := open(700)
		bid := func(user string, cents int64, want int) {
			t.Helper()
			call(t, r, user, "POST", "/api/auctions/"+a.ID+"/bids", fmt.Sprintf(`{"cents":%d}`, cents), want, nil)
		}
		bid("", 500, 401)
		bid("ann", 500, 409)
		bid("eve", 499, 409)
		bid("eve", 500, 200)
		bid("eve", 900, 409)
		bid("bob", 599, 409)
		bid("bob", 600, 200)
		bid("eve", 700, 200)
		var seen View
		text := call(t, r, "bob", "GET", "/api/auctions/"+a.ID, "", 200, &seen)
		if seen.PriceCents != 700 || seen.NextCents != 800 || seen.Reserve != "met" || seen.ReserveCents != 0 || len(seen.History) != 3 || seen.History[0].Who != "Bidder 1" || !seen.History[1].Mine || strings.Contains(text, `"eve"`) || strings.Contains(text, `"ann"`) {
			t.Fatal(text)
		}
		call(t, r, "ann", "POST", "/api/auctions/"+a.ID+"/cancel", "", 409, nil)
		if len(outbid) != 2 || <-outbid != "eve" || <-outbid != "bob" {
			t.Fatal("wrong people were told")
		}
		if m.DeleteUser(ctx, "eve") == nil || m.DeleteUser(ctx, "ann") == nil {
			t.Fatal("deleted a user with an open auction")
		}
		over(a.ID, "ends_at")
		status(a.ID, Won)
		bid("bob", 5000, 409)
		if _, err := m.ToBuy(ctx, a.ID, "bob"); err == nil {
			t.Fatal("bob did not win")
		}
		buy := func(user string) error {
			return dbtable.Tx(ctx, db, func(tx *sql.Tx) error { return m.Bought(ctx, tx, a.ID, user) })
		}
		if err := buy("bob"); err == nil {
			t.Fatal("bob bought it")
		}
		if err := errors.Join(buy("eve"), m.DeleteUser(ctx, "eve")); err != nil {
			t.Fatal(err)
		}
		if buy("eve") == nil {
			t.Fatal("bought twice")
		}
		status(a.ID, Sold)

		// Below the reserve the seller decides.
		a = open(5000)
		bid("bob", 500, 200)
		over(a.ID, "ends_at")
		status(a.ID, Decide)
		call(t, r, "bob", "POST", "/api/auctions/"+a.ID+"/answer", `{"accept":true}`, 404, nil)
		call(t, r, "ann", "POST", "/api/auctions/"+a.ID+"/answer", `{"accept":true}`, 200, nil)
		over(a.ID, "until_at")
		status(a.ID, Expired)
		a = open(5000)
		bid("bob", 500, 200)
		over(a.ID, "ends_at")
		over(a.ID, "until_at")
		status(a.ID, Rejected)

		a = open(0)
		over(a.ID, "ends_at")
		status(a.ID, Unsold)
		a = open(0)
		call(t, r, "bob", "POST", "/api/auctions/"+a.ID+"/cancel", "", 404, nil)
		call(t, r, "bob", "POST", "/api/auctions/admin/"+a.ID+"/cancel", "", 403, nil)
		call(t, r, "ann", "POST", "/api/auctions/"+a.ID+"/cancel", "", 200, nil)
		if stock != 4 { // only the sold one is gone
			t.Fatal("stock ", stock)
		}

		// Many people at the same moment: every accepted bid is higher than the one before.
		a = open(0)
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() { _, _ = m.Bid(ctx, a.ID, fmt.Sprintf("u%d", i), 500+int64(i)*100) })
		}
		wg.Wait()
		now, err := m.Auction(ctx, a.ID)
		bids, err2 := m.Bids(ctx, a.ID)
		if err != nil || err2 != nil || now.Bids == 0 || int64(len(bids)) != now.Bids || bids[0].Cents != now.PriceCents || bids[0].UserID != now.WinnerID {
			t.Fatal(now, bids, err, err2)
		}
		var list []View
		if call(t, r, "", "GET", "/api/auctions", "", 200, &list); len(list) != 1 {
			t.Fatal(list)
		}
		if call(t, r, "", "GET", "/api/auctions?after="+a.ID, "", 200, &list); len(list) != 0 {
			t.Fatal(list)
		}
		var mine struct{ Selling, Bidding []View }
		if call(t, r, "bob", "GET", "/api/auctions/mine", "", 200, &mine); len(mine.Selling) != 0 || len(mine.Bidding) != 3 {
			t.Fatal(mine)
		}
		var all []Auction
		if call(t, r, "boss", "GET", "/api/auctions/admin?status=sold", "", 200, &all); len(all) != 1 || all[0].WinnerID != "" {
			t.Fatal(all)
		}
	})
}

func onlyBoss(c *gin.Context) {
	if c.GetHeader("X-User") != "boss" {
		c.AbortWithStatus(http.StatusForbidden)
	}
}

func eachDatabase(t *testing.T, names []string, test func(t *testing.T, db *sql.DB, dialect, table string)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			table := fmt.Sprintf("nz_test_%d", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, name := range names {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + table + name); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, db.DB, name, table)
		})
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func TestLateBidAndSecondBidder(t *testing.T) {
	eachDatabase(t, []string{"auctions", "bids"}, func(t *testing.T, db *sql.DB, dialect, table string) {
		ctx, back := t.Context(), 0
		m := New(Config{DB: db, Dialect: dialect, TablePrefix: table, ExtraTime: 2 * time.Minute, SecondBid: true,
			Items:   func(context.Context, string, string) ([]Item, error) { return []Item{{ID: "lamp"}}, nil },
			Release: func(context.Context, *sql.Tx, string) error { back++; return nil },
		})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		a, err := m.Create(ctx, NewAuction{Item: "lamp", SellerID: "ann", StartCents: 100, StepCents: 100, EndsAt: time.Now().Add(time.Hour).UnixMilli()})
		if err != nil {
			t.Fatal(err)
		}
		bid := func(user string, cents int64) Auction {
			t.Helper()
			now, err := m.Bid(ctx, a.ID, user, cents)
			if err != nil {
				t.Fatal(err)
			}
			return now
		}
		m.config.Hidden = func(_ context.Context, a Auction) (bool, error) { return a.SellerID == "ann", nil }
		if all, err := m.Auctions(ctx, ""); err != nil || len(all) != 0 {
			t.Error("a hidden auction is in the list: ", all, err)
		}
		if _, err := m.Bid(ctx, a.ID, "bob", 100); err == nil {
			t.Error("a bid on a hidden auction")
		}
		m.config.Hidden = nil
		if all, err := m.Auctions(ctx, ""); err != nil || len(all) != 1 {
			t.Error("the auction does not come back: ", all, err)
		}
		if now := bid("bob", 100); now.EndsAt != a.EndsAt {
			t.Fatal("an early bid moved the end")
		}
		if _, err := m.auctions.Exec(ctx, "UPDATE {t} SET ends_at = ? WHERE id = ?", time.Now().Add(20*time.Second).UnixMilli(), a.ID); err != nil {
			t.Fatal(err)
		}
		bid("eve", 200)
		bid("bob", 300)
		if now := bid("eve", 400); now.EndsAt < time.Now().Add(110*time.Second).UnixMilli() {
			t.Fatal("a late bid did not move the end")
		}
		for _, want := range []struct {
			column, status, winner string
			cents                  int64
			back                   int
		}{{"ends_at", Won, "eve", 400, 0}, {"until_at", Won, "bob", 300, 0}, {"until_at", Expired, "bob", 300, 1}} {
			if _, err := m.auctions.Exec(ctx, "UPDATE {t} SET "+want.column+" = 1 WHERE id = ?", a.ID); err != nil {
				t.Fatal(err)
			}
			if err := m.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			now, err := m.Auction(ctx, a.ID)
			if err != nil || now.Status != want.status || now.WinnerID != want.winner || now.PriceCents != want.cents || back != want.back {
				t.Fatal(now, back, "want", want, err)
			}
		}
	})
}
