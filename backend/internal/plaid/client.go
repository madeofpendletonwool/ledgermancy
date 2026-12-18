// Package plaid wraps the Plaid API with the narrow surface Ledgermancy
// needs, translating Plaid's wire types into domain values — most importantly
// converting amounts into exact decimals.
package plaid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	plaidapi "github.com/plaid/plaid-go/v40/plaid"
	"github.com/shopspring/decimal"

	"github.com/madeofpendletonwool/ledgermancy/backend/internal/config"
)

// maxTransactionHistoryDays is Plaid's maximum lookback (730 days / 2 years).
// Requested at link time because it cannot be raised afterwards.
const maxTransactionHistoryDays = 730

// Client is a thin wrapper over the generated Plaid SDK.
type Client struct {
	api *plaidapi.PlaidApiService
	// products are REQUIRED of an institution: Link only offers institutions
	// supporting every one of them. Keep this minimal.
	products []plaidapi.Products
	// optional are best-effort. Plaid still shows institutions that don't
	// support them, and only extracts (and bills) them where the chosen
	// institution and accounts do. This is where Investments and Liabilities
	// belong — putting them in products would silently shrink the institution
	// list every user picks from.
	optional []plaidapi.Products
	webhook  string
}

// New builds a Plaid client for the configured environment.
func New(cfg config.PlaidConfig) (*Client, error) {
	if cfg.ClientID == "" || cfg.Secret == "" {
		return nil, errors.New("PLAID_CLIENT_ID and PLAID_SECRET are required")
	}

	env, err := environment(cfg.Env)
	if err != nil {
		return nil, err
	}

	apiCfg := plaidapi.NewConfiguration()
	apiCfg.AddDefaultHeader("PLAID-CLIENT-ID", cfg.ClientID)
	apiCfg.AddDefaultHeader("PLAID-SECRET", cfg.Secret)
	apiCfg.UseEnvironment(env)
	apiCfg.HTTPClient = &http.Client{Timeout: 60 * time.Second}

	products, err := parseProducts(cfg.Products)
	if err != nil {
		return nil, err
	}
	optional, err := parseOptionalProducts(cfg.OptionalProducts)
	if err != nil {
		return nil, err
	}
	// Plaid rejects a product appearing in both arrays.
	optional = slices.DeleteFunc(optional, func(p plaidapi.Products) bool {
		return slices.Contains(products, p)
	})

	return &Client{
		api:      plaidapi.NewAPIClient(apiCfg).PlaidApi,
		products: products,
		optional: optional,
		webhook:  cfg.WebhookURL,
	}, nil
}

func environment(name string) (plaidapi.Environment, error) {
	switch name {
	case "sandbox":
		return plaidapi.Sandbox, nil
	case "production":
		return plaidapi.Production, nil
	default:
		// Plaid retired the separate "development" environment; sandbox and
		// production are the only valid targets.
		return "", fmt.Errorf("PLAID_ENV must be sandbox or production, got %q", name)
	}
}

func parseProducts(names []string) ([]plaidapi.Products, error) {
	if len(names) == 0 {
		return nil, errors.New("at least one Plaid product must be configured")
	}
	return parseOptionalProducts(names)
}

// parseOptionalProducts is parseProducts without the non-empty requirement:
// having no optional products is a valid configuration.
func parseOptionalProducts(names []string) ([]plaidapi.Products, error) {
	out := make([]plaidapi.Products, 0, len(names))
	for _, name := range names {
		switch name {
		case "transactions":
			out = append(out, plaidapi.PRODUCTS_TRANSACTIONS)
		case "investments":
			out = append(out, plaidapi.PRODUCTS_INVESTMENTS)
		case "liabilities":
			out = append(out, plaidapi.PRODUCTS_LIABILITIES)
		default:
			return nil, fmt.Errorf("unsupported Plaid product %q", name)
		}
	}
	return out, nil
}

// Products reports which Plaid products an institution must support to be
// offered at link time.
func (c *Client) Products() []string { return productNames(c.products) }

// OptionalProducts reports the best-effort products: pulled where supported,
// never a barrier to picking an institution.
func (c *Client) OptionalProducts() []string { return productNames(c.optional) }

// SyncProducts is what the optional sync modules gate on: everything the
// operator has opted into, required or best-effort.
//
// This is deliberately the CONFIG, not plaid_items.products. An access token
// serves whatever the institution supports, so enabling a product here starts
// pulling it for Items that already exist — no relink, and no lost history. See
// the gate note in modules.go.
func (c *Client) SyncProducts() []string {
	return append(productNames(c.products), productNames(c.optional)...)
}

func productNames(products []plaidapi.Products) []string {
	out := make([]string, 0, len(products))
	for _, p := range products {
		out = append(out, string(p))
	}
	return out
}

// baseLinkTokenRequest builds the parts every Link flow shares, regardless of
// whether Link will run in create or update mode.
func (c *Client) baseLinkTokenRequest(userID, displayName string) *plaidapi.LinkTokenCreateRequest {
	req := plaidapi.NewLinkTokenCreateRequest(
		"Ledgermancy",
		"en",
		[]plaidapi.CountryCode{plaidapi.COUNTRYCODE_US},
	)

	user := plaidapi.LinkTokenCreateRequestUser{ClientUserId: userID}
	if displayName != "" {
		user.SetLegalName(displayName)
	}
	req.SetUser(user)

	// Only set a webhook when one is configured; Plaid rejects an empty string.
	if c.webhook != "" {
		req.SetWebhook(c.webhook)
	}
	return req
}

// newLinkTokenRequest builds a create-mode request: a brand new Item.
func (c *Client) newLinkTokenRequest(userID, displayName string) *plaidapi.LinkTokenCreateRequest {
	req := c.baseLinkTokenRequest(userID, displayName)
	req.SetProducts(c.products)

	// Investments and Liabilities go here rather than in products, because
	// products is a HARD filter: Link only offers institutions supporting every
	// one of them, so listing Liabilities would hide every bank that doesn't do
	// loans from a user who only wanted their chequing account. optional_products
	// keeps the full institution list and pulls the extra data wherever the
	// chosen institution and accounts support it.
	if len(c.optional) > 0 {
		req.SetOptionalProducts(c.optional)
	}

	// Ask for the maximum history Plaid will give.
	//
	// This is the single most consequential line in the link flow. The default
	// is 90 days, and Plaid's own documentation is explicit that "once
	// Transactions has been added to an Item, this value cannot be updated" —
	// so an item linked without it is capped at 90 days *permanently*, and the
	// only remedy is to unlink and relink the institution. Since the whole
	// point of this app is a year or more of spending history, that default
	// would quietly defeat it.
	//
	// The cost is a slower first sync, which is a one-time price worth paying.
	if HasProduct(c.Products(), ProductTransactions) {
		transactions := plaidapi.NewLinkTokenTransactions()
		transactions.SetDaysRequested(maxTransactionHistoryDays)
		req.SetTransactions(*transactions)
	}
	return req
}

// newUpdateLinkTokenRequest builds an update-mode request: repair an existing
// Item in place.
//
// The three differences from create mode are all load-bearing:
//
//   - access_token is what puts Link in update mode at all.
//   - products must be omitted. Plaid rejects a request carrying both an access
//     token and a product list; update mode inherits the Item's products.
//   - transactions.days_requested must be omitted. The history window is fixed
//     at original link time and cannot be widened by an update, so setting it is
//     at best ignored and at worst an error. Preserving the window the Item
//     already has is the entire point of reconnecting rather than relinking.
//
// Account selection is also enabled, so the user can re-share accounts. Without
// it an Item failing with NO_ACCOUNTS can log in again but still has nothing
// to share, and reconnecting would fix nothing. (Most US OAuth institutions
// show account selection in update mode regardless; this covers the rest.)
func (c *Client) newUpdateLinkTokenRequest(userID, displayName, accessToken string) *plaidapi.LinkTokenCreateRequest {
	req := c.baseLinkTokenRequest(userID, displayName)
	req.SetAccessToken(accessToken)
	update := plaidapi.NewLinkTokenCreateRequestUpdate()
	update.SetAccountSelectionEnabled(true)
	req.SetUpdate(*update)
	return req
}

// CreateLinkToken returns a short-lived token used to open Plaid Link.
func (c *Client) CreateLinkToken(ctx context.Context, userID, displayName string) (string, error) {
	req := c.newLinkTokenRequest(userID, displayName)

	resp, _, err := c.api.LinkTokenCreate(ctx).LinkTokenCreateRequest(*req).Execute()
	if err != nil {
		return "", wrapErr("create link token", err)
	}
	return resp.GetLinkToken(), nil
}

// CreateUpdateLinkToken mints a Link token that repairs an existing Item in
// place rather than creating a new one.
//
// This is the recovery path out of login_required / revoked: the user
// re-authenticates (or re-shares accounts) and the Item keeps its id, its
// accounts, its transactions, and its history window. Relinking from scratch
// would orphan all of it.
func (c *Client) CreateUpdateLinkToken(ctx context.Context, userID, displayName, accessToken string) (string, error) {
	req := c.newUpdateLinkTokenRequest(userID, displayName, accessToken)

	resp, _, err := c.api.LinkTokenCreate(ctx).LinkTokenCreateRequest(*req).Execute()
	if err != nil {
		return "", wrapErr("create update link token", err)
	}
	return resp.GetLinkToken(), nil
}

// ExchangePublicToken swaps the short-lived public token Link returns for a
// long-lived access token plus its item id.
func (c *Client) ExchangePublicToken(ctx context.Context, publicToken string) (accessToken, itemID string, err error) {
	req := plaidapi.NewItemPublicTokenExchangeRequest(publicToken)
	resp, _, err := c.api.ItemPublicTokenExchange(ctx).ItemPublicTokenExchangeRequest(*req).Execute()
	if err != nil {
		return "", "", wrapErr("exchange public token", err)
	}
	return resp.GetAccessToken(), resp.GetItemId(), nil
}

// Institution describes the bank behind an item.
type Institution struct {
	ID   string
	Name string
}

// GetInstitution resolves the institution for an access token. A failure here
// is not fatal to linking — the item still works, it just displays unnamed —
// so callers may ignore the error.
func (c *Client) GetInstitution(ctx context.Context, accessToken string) (Institution, error) {
	itemResp, _, err := c.api.ItemGet(ctx).
		ItemGetRequest(*plaidapi.NewItemGetRequest(accessToken)).Execute()
	if err != nil {
		return Institution{}, wrapErr("get item", err)
	}

	id := itemResp.Item.GetInstitutionId()
	if id == "" {
		return Institution{}, nil
	}

	instResp, _, err := c.api.InstitutionsGetById(ctx).
		InstitutionsGetByIdRequest(*plaidapi.NewInstitutionsGetByIdRequest(
			id, []plaidapi.CountryCode{plaidapi.COUNTRYCODE_US})).Execute()
	if err != nil {
		return Institution{ID: id}, wrapErr("get institution", err)
	}
	return Institution{ID: id, Name: instResp.Institution.GetName()}, nil
}

// Account is a Plaid account normalized for storage.
type Account struct {
	PlaidAccountID   string
	Name             string
	OfficialName     *string
	Mask             *string
	Type             string
	Subtype          *string
	CurrentBalance   decimal.NullDecimal
	AvailableBalance decimal.NullDecimal
	CreditLimit      decimal.NullDecimal
	Currency         string
}

// GetAccounts returns the item's accounts with current balances.
func (c *Client) GetAccounts(ctx context.Context, accessToken string) ([]Account, error) {
	resp, _, err := c.api.AccountsGet(ctx).
		AccountsGetRequest(*plaidapi.NewAccountsGetRequest(accessToken)).Execute()
	if err != nil {
		return nil, wrapErr("get accounts", err)
	}

	out := make([]Account, 0, len(resp.GetAccounts()))
	for _, a := range resp.GetAccounts() {
		out = append(out, convertAccount(a))
	}
	return out, nil
}

func convertAccount(a plaidapi.AccountBase) Account {
	bal := a.GetBalances()

	currency := bal.GetIsoCurrencyCode()
	if currency == "" {
		currency = "USD"
	}

	var subtype *string
	if s := a.GetSubtype(); s != "" {
		v := string(s)
		subtype = &v
	}

	return Account{
		PlaidAccountID:   a.GetAccountId(),
		Name:             a.GetName(),
		OfficialName:     optionalString(a.GetOfficialName()),
		Mask:             optionalString(a.GetMask()),
		Type:             string(a.GetType()),
		Subtype:          subtype,
		CurrentBalance:   money(bal.Current.Get()),
		AvailableBalance: money(bal.Available.Get()),
		CreditLimit:      money(bal.Limit.Get()),
		Currency:         currency,
	}
}

// SyncPage is one page of /transactions/sync output.
type SyncPage struct {
	Added      []Transaction
	Modified   []Transaction
	Removed    []string
	NextCursor string
	HasMore    bool
}

// Transaction is a Plaid transaction normalized for storage.
type Transaction struct {
	PlaidTransactionID   string
	PlaidAccountID       string
	Amount               decimal.Decimal
	Currency             string
	Date                 time.Time
	AuthorizedDate       *time.Time
	Name                 string
	MerchantName         *string
	Pending              bool
	PendingTransactionID *string
	PFCPrimary           *string
	PFCDetailed          *string
	Raw                  []byte
}

// RefreshTransactions asks Plaid to pull fresh data from the institution now.
//
// This is necessary because /transactions/sync only ever returns what Plaid
// has already cached. Plaid refreshes a background item on its own schedule —
// typically a few times a day, but observed to stall for far longer on some
// institutions — and until it does, syncing on any cadence just re-reads the
// same rows. This is the only call that makes Plaid go to the bank.
//
// It returns as soon as Plaid accepts the request; the pull itself is
// asynchronous and lands via a SYNC_UPDATES_AVAILABLE webhook. Plaid rate
// limits this per item, so callers must space it out rather than calling it on
// every sync.
func (c *Client) RefreshTransactions(ctx context.Context, accessToken string) error {
	req := plaidapi.NewTransactionsRefreshRequest(accessToken)
	if _, _, err := c.api.TransactionsRefresh(ctx).TransactionsRefreshRequest(*req).Execute(); err != nil {
		return wrapErr("refresh transactions", err)
	}
	return nil
}

// SyncTransactions fetches one page of updates. Pass an empty cursor to start
// from the beginning of the item's history.
func (c *Client) SyncTransactions(ctx context.Context, accessToken, cursor string) (SyncPage, error) {
	req := plaidapi.NewTransactionsSyncRequest(accessToken)
	if cursor != "" {
		req.SetCursor(cursor)
	}
	// 500 is Plaid's maximum page size. Larger pages mean fewer round trips
	// during the initial backfill, which can span two years of history.
	req.SetCount(500)

	resp, _, err := c.api.TransactionsSync(ctx).TransactionsSyncRequest(*req).Execute()
	if err != nil {
		return SyncPage{}, wrapErr("sync transactions", err)
	}

	page := SyncPage{
		NextCursor: resp.GetNextCursor(),
		HasMore:    resp.GetHasMore(),
		Added:      make([]Transaction, 0, len(resp.GetAdded())),
		Modified:   make([]Transaction, 0, len(resp.GetModified())),
		Removed:    make([]string, 0, len(resp.GetRemoved())),
	}

	for _, t := range resp.GetAdded() {
		converted, err := convertTransaction(t)
		if err != nil {
			return SyncPage{}, err
		}
		page.Added = append(page.Added, converted)
	}
	for _, t := range resp.GetModified() {
		converted, err := convertTransaction(t)
		if err != nil {
			return SyncPage{}, err
		}
		page.Modified = append(page.Modified, converted)
	}
	for _, r := range resp.GetRemoved() {
		page.Removed = append(page.Removed, r.GetTransactionId())
	}

	return page, nil
}

func convertTransaction(t plaidapi.Transaction) (Transaction, error) {
	date, err := time.Parse(time.DateOnly, t.GetDate())
	if err != nil {
		return Transaction{}, fmt.Errorf("parse transaction date %q: %w", t.GetDate(), err)
	}

	var authorized *time.Time
	if raw := t.GetAuthorizedDate(); raw != "" {
		if parsed, err := time.Parse(time.DateOnly, raw); err == nil {
			authorized = &parsed
		}
	}

	currency := t.GetIsoCurrencyCode()
	if currency == "" {
		currency = "USD"
	}

	var pfcPrimary, pfcDetailed *string
	if pfc, ok := t.GetPersonalFinanceCategoryOk(); ok && pfc != nil {
		p, d := pfc.GetPrimary(), pfc.GetDetailed()
		if p != "" {
			pfcPrimary = &p
		}
		if d != "" {
			pfcDetailed = &d
		}
	}

	// Keep the untouched payload so anything derived can be recomputed later
	// without re-fetching from Plaid.
	raw, err := json.Marshal(t)
	if err != nil {
		return Transaction{}, fmt.Errorf("marshal raw transaction: %w", err)
	}

	return Transaction{
		PlaidTransactionID:   t.GetTransactionId(),
		PlaidAccountID:       t.GetAccountId(),
		Amount:               amountToDecimal(t.GetAmount()),
		Currency:             currency,
		Date:                 date,
		AuthorizedDate:       authorized,
		Name:                 t.GetName(),
		MerchantName:         merchantNameIfConfident(t.GetMerchantName(), t.GetCounterparties()),
		Pending:              t.GetPending(),
		PendingTransactionID: optionalString(t.GetPendingTransactionId()),
		PFCPrimary:           pfcPrimary,
		PFCDetailed:          pfcDetailed,
		Raw:                  raw,
	}, nil
}

// amountToDecimal converts a Plaid amount into an exact decimal.
//
// The generated SDK decodes amounts as float64, so a float is unavoidable at
// this boundary — it is the only place one appears in the money path.
// decimal.NewFromFloat is exact for these values because it formats with
// strconv 'f'/-1, which produces the shortest decimal that round-trips to the
// same float64. For currency amounts (at most a few significant digits after
// the point) that is always the literal value Plaid sent: 12.34 becomes
// exactly 12.34, not 12.339999999999999. Everything downstream is decimal.
func amountToDecimal(f float64) decimal.Decimal {
	return decimal.NewFromFloat(f)
}

// money converts an optional Plaid balance into a nullable decimal.
func money(f *float64) decimal.NullDecimal {
	if f == nil {
		return decimal.NullDecimal{}
	}
	return decimal.NullDecimal{Decimal: amountToDecimal(*f), Valid: true}
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// merchantNameIfConfident returns Plaid's merchant_name only when the strongest
// counterparty Plaid extracted is at least MEDIUM confidence.
//
// Plaid's own confidence_level docs define LOW as "we didn't find a matching
// counterparty in our records, so we are returning a cleansed name parsed out of
// the request description." That cleansed fragment is a guess, not a match, and
// keying or displaying it invents merchants — a bank-masked BP charge became
// "Runn" this way. Dropping it here lets MerchantKey fall back to the raw
// transaction name, which is always honest about what the bank actually sent.
func merchantNameIfConfident(name string, counterparties []plaidapi.TransactionCounterparty) *string {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	best := -1
	for i := range counterparties {
		if rank := confidenceRank(counterparties[i].GetConfidenceLevel()); rank > best {
			best = rank
		}
	}
	if best < confidenceMedium {
		return nil
	}
	return &name
}

// confidenceRank orders Plaid's confidence_level values so the strongest
// counterparty on a transaction can be selected. See the Counterparty model's
// field doc for the level definitions; anything below MEDIUM means Plaid did
// not actually recognise the merchant.
func confidenceRank(level string) int {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "VERY_HIGH":
		return 4
	case "HIGH":
		return 3
	case "MEDIUM":
		return 2
	case "LOW":
		return 1
	case "UNKNOWN":
		return 0
	default:
		return -1
	}
}

const confidenceMedium = 2

// plaidID adapts an identifier Plaid always supplies to the nullable column it
// is now stored in.
//
// The columns holding Plaid identity (accounts.plaid_account_id,
// securities.plaid_security_id, investment_transactions.plaid_investment_-
// transaction_id) became nullable in 00053 so that manual rows, which have no
// Plaid identity at all, can exist alongside synced ones. Nothing about the
// sync path changed: every row it writes has these values.
//
// Deliberately NOT optionalString. That maps "" to NULL, and NULL is the one
// value these columns must never take on a synced row: each is the ON CONFLICT
// target of an upsert, a NULL conflicts with nothing, and the result would be a
// fresh duplicate account on every single sync rather than a visible error.
// Passing the value through as-is lets the accounts_plaid_owner CHECK reject it
// loudly instead.
func plaidID(s string) *string { return &s }

// wrapErr surfaces Plaid's structured error details, which carry the error
// code needed to distinguish "user must re-authenticate" from a transient
// failure worth retrying.
func wrapErr(what string, err error) error {
	var plaidErr plaidapi.GenericOpenAPIError
	if errors.As(err, &plaidErr) {
		var body struct {
			ErrorType    string `json:"error_type"`
			ErrorCode    string `json:"error_code"`
			ErrorMessage string `json:"error_message"`
		}
		if json.Unmarshal(plaidErr.Body(), &body) == nil && body.ErrorCode != "" {
			return fmt.Errorf("%s: plaid %s/%s: %s",
				what, body.ErrorType, body.ErrorCode, body.ErrorMessage)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}
