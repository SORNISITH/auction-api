// Demo of auction-api: go run ./example, then open http://127.0.0.1:8131
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"log"
	"net/http"
	"time"

	auctionapi "github.com/SORNISITH/auction-api"
	authapi "github.com/SORNISITH/auth-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// demoAuth [Private]: everyone is the user "demo", never use it in a real app.
type demoAuth struct{}

func (demoAuth) CurrentUser(*gin.Context) (authapi.User, bool) {
	return authapi.User{ID: "demo", Email: "demo@example.com"}, true
}
func (demoAuth) InjectUser() gin.HandlerFunc  { return func(*gin.Context) {} }
func (demoAuth) RequireAuth() gin.HandlerFunc { return func(*gin.Context) {} }

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	r := gin.New()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())
	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme}); err != nil {
			log.Print(err)
		}
	})

	items := []auctionapi.Item{
		{ID: "item1", Title: "Vintage Tea Pot", Link: "#item1"},
		{ID: "item2", Title: "Silk Krama", Link: "#item2"},
	}
	auctions := auctionapi.New(auctionapi.Config{
		Router: r, Auth: demoAuth{}, DB: db, Dialect: "sqlite", Admin: func(*gin.Context) {},
		Items: func(_ context.Context, _ string, id string) ([]auctionapi.Item, error) {
			if id == "" {
				return items, nil
			}
			for _, it := range items {
				if it.ID == id {
					return []auctionapi.Item{it}, nil
				}
			}
			return nil, nil
		},
	})
	check(auctions.Init())
	_, err = auctions.Create(context.Background(), auctionapi.NewAuction{
		SellerID:   "seller1",
		Item:       "item1",
		StartCents: 1000,
		StepCents:  100,
		EndsAt:     time.Now().Add(24 * time.Hour).UnixMilli(),
	})
	check(err)
	check(r.Run("127.0.0.1:8131"))
}
