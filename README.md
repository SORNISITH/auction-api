# auction-api: Auctions with bids for a shop or marketplace

**[Example](https://sornisith.github.io/example/auction-api)**

People sell a thing to the person with the highest bid. Two bids at the same moment can never both win, the database decides. The seller can keep a secret lowest price, the winner has some days to buy.

## Configuration

```go
auctions := auctionapi.New(auctionapi.Config{
	Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("auctions", "manage"),
	Items: items, UI: auctionui.New(auctionui.Config{BuyURL: "/checkout/"}),
})
err := auctions.Init()
jobs.Every("auctions", time.Minute, auctions.Finish) // ends the auctions
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Items` | `func(ctx, userID, id string) ([]Item, error)` | required; what this user may sell, only one with `id` |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Seller` | `gin.HandlerFunc` | none = every signed-in user may sell |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `Reserve` | `func(ctx, tx *sql.Tx, item string) error` | none; take one from the stock |
| `Release` | `func(ctx, tx *sql.Tx, item string) error` | none; put it back when it is not sold |
| `AskSeller` | `bool` | `false`: the seller decides only below the secret price; `true`: always |
| `DecideTime` | `time.Duration` | `72 * time.Hour` for the seller |
| `BuyTime` | `time.Duration` | `72 * time.Hour` for the winner |
| `ExtraTime` | `time.Duration` | `0` = off; `2 * time.Minute`: a bid in the last 2 minutes moves the end to 2 minutes later |
| `SecondBid` | `bool` | `false`; `true`: when the winner does not buy, the second bidder gets the item for the own bid, once |
| `Hidden` | `func(ctx, Auction) (bool, error)` | none; `true`: nobody sees the auction or bids on it, only its seller and the `Admin` |
| `MaxTime` | `time.Duration` | `30 * 24 * time.Hour` |
| `OnChange` | `func(ctx, a Auction)` | none; every new status |
| `OnOutbid` | `func(ctx, a Auction, userID string)` | none; this user had the highest bid |
| `Currency` | `string` | `"USD"`, prices in cents; `"KHR"` in riel |
| `UI` | `auctionapi.Frontend` | none; `auctionui.New(...)` |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `TablePrefix` | `string` | `"nz_auction_"` |
| `Prefix` | `string` | `"/api/auctions"` |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
auctionapi.Config{
	Items: func(ctx context.Context, userID, id string) ([]auctionapi.Item, error) {
		return myThings(ctx, userID, id) // {ID: "7", Title: "Old lamp", Image: "/lamp.webp", Link: "/things/7"}
	},
	OnOutbid: func(ctx context.Context, a auctionapi.Auction, userID string) {
		_ = notify.Send(ctx, "user:"+userID, notifyapi.Note{Title: "Somebody has a higher bid: " + a.Title, Link: "/auctions/" + a.ID})
	},
}
```

The order of the winner, in your own transaction:

```go
a, err := auctions.ToBuy(ctx, id, user.ID) // a.PriceCents, a.Item
err = dbtable.Tx(ctx, db.DB, func(tx *sql.Tx) error {
	return errors.Join(auctions.Bought(ctx, tx, a.ID, user.ID), saveOrder(ctx, tx, a))
})
```

## API

- `auctionapi.New(config Config) *Module`, `(m *Module) Init() error`, `Finish(ctx) error`
- `Create(ctx, NewAuction) (Auction, error)`, `Bid(ctx, id, userID, cents) (Auction, error)`
- `Answer(ctx, id, userID, accept, note) (Auction, error)`, `Cancel(ctx, id, userID) (Auction, error)`: `userID ""` = the staff
- `Auction(ctx, id)`, `Auctions(ctx, after)`, `Bids(ctx, id)`, `Selling(ctx, userID)`, `Bidding(ctx, userID)`, `All(ctx, status)`
- `ToBuy(ctx, id, userID) (Auction, error)`, `Bought(ctx, tx, id, userID) error`, `DeleteUser(ctx, userID) error`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/auctions?after=ID` | open auctions, the next to end first |
| `GET` | `/api/auctions/:id` | one auction with its bids, bidders are "Bidder 1" |
| `POST` | `/api/auctions/:id/bids` | `{"cents": 1500}`, `409` when somebody was faster |
| `GET` | `/api/auctions/mine` | `{"selling": [], "bidding": []}` |
| `GET` | `/api/auctions/items` | what I may sell |
| `POST` | `/api/auctions` | `{"item", "start_cents", "step_cents", "reserve_cents", "starts_at", "ends_at"}` |
| `POST` | `/api/auctions/:id/answer` | the seller: `{"accept": true, "note": ""}` |
| `POST` | `/api/auctions/:id/cancel` | the seller, before the first bid |
| `GET` | `/api/auctions/admin?status=won` | all auctions, needs `Admin` |
| `POST` | `/api/auctions/admin/:id/cancel` | needs `Admin` |

## Status

| Status | Meaning | Next |
| --- | --- | --- |
| `open` | people can bid | `won`, `decide`, `unsold`, `cancelled` |
| `decide` | the seller accepts or refuses | `won`, `rejected`, `cancelled` |
| `won` | the winner has to buy | `sold`, `expired`, `cancelled` |

## Limits

- A bid is one price: no automatic bids up to a maximum.
- `ExtraTime` has no last end: the auction goes on while people bid.
- `SecondBid`: `OnChange` gets `won` again, or `decide` with `AskSeller` or below the secret price, with the second bidder in `WinnerID`.
- The secret price is only told to the seller, others see if it is reached.
