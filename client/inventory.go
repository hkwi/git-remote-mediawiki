package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type PageInventory struct {
	Context    context.Context
	HTTPClient *http.Client
	APIURL     string
}

type PageState struct {
	ID      int64   `json:"pageid"`
	Title   string  `json:"title"`
	Missing bool    `json:"missing"`
	Content *string `json:"-"`
}

type inventoryPage struct {
	PageState
	Invalid   bool `json:"invalid"`
	Revisions []struct {
		Slots struct {
			Main struct {
				Content *string `json:"content"`
			} `json:"main"`
		} `json:"slots"`
	} `json:"revisions"`
}

type inventoryResult struct {
	Namespaces map[string]struct {
		ID        *int   `json:"id"`
		Name      string `json:"name"`
		Canonical string `json:"canonical"`
	} `json:"namespaces"`
	AllPages        []inventoryPage `json:"allpages"`
	CategoryMembers []inventoryPage `json:"categorymembers"`
	Pages           []inventoryPage `json:"pages"`
	Normalized      []struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"normalized"`
}

func (i PageInventory) query(params url.Values) (*inventoryResult, map[string]string, error) {
	params.Set("action", "query")
	params.Set("format", "json")
	params.Set("formatversion", "2")
	httpClient := i.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	ctx := i.Context
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, i.APIURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "git-mediawiki-go/0.1")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("inventory API: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Query    *inventoryResult           `json:"query"`
		Continue map[string]string          `json:"continue"`
		Warnings map[string]json.RawMessage `json:"warnings"`
		Error    *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, nil, fmt.Errorf("decode inventory API response: %w", err)
	}
	if result.Error != nil {
		return nil, nil, fmt.Errorf("inventory API: %s", result.Error.Code)
	}
	if result.Query == nil || len(result.Warnings) != 0 {
		return nil, nil, fmt.Errorf("inventory API returned an incomplete or warned response")
	}
	return result.Query, result.Continue, nil
}

func (i PageInventory) NamespaceIDs() (map[string]int, error) {
	result, next, err := i.query(url.Values{"meta": {"siteinfo"}, "siprop": {"namespaces"}})
	if err != nil {
		return nil, err
	}
	if len(result.Namespaces) == 0 || len(next) != 0 {
		return nil, fmt.Errorf("incomplete namespace inventory")
	}
	ids := make(map[string]int)
	for key, ns := range result.Namespaces {
		if ns.ID == nil || key != strconv.Itoa(*ns.ID) {
			return nil, fmt.Errorf("invalid namespace inventory")
		}
		for _, name := range []string{ns.Name, ns.Canonical} {
			if name == "" {
				continue
			}
			if id, found := ids[name]; found && id != *ns.ID {
				return nil, fmt.Errorf("ambiguous namespace %q", name)
			}
			ids[name] = *ns.ID
		}
	}
	return ids, nil
}

func (i PageInventory) Namespace(namespace int) ([]PageState, error) {
	return i.list(url.Values{
		"list": {"allpages"}, "apnamespace": {strconv.Itoa(namespace)}, "aplimit": {"max"},
		"apfilterredir": {"all"},
	}, "apcontinue", func(q *inventoryResult) []inventoryPage { return q.AllPages })
}

func (i PageInventory) Category(category string) ([]PageState, error) {
	if !strings.Contains(category, ":") {
		category = "Category:" + category
	}
	return i.list(url.Values{
		"list": {"categorymembers"}, "cmtitle": {category}, "cmlimit": {"max"}, "cmprop": {"ids|title"},
	}, "cmcontinue", func(q *inventoryResult) []inventoryPage { return q.CategoryMembers })
}

func (i PageInventory) list(params url.Values, cursor string, selectPages func(*inventoryResult) []inventoryPage) ([]PageState, error) {
	var pages []PageState
	seen := make(map[string]bool)
	for {
		result, next, err := i.query(params)
		if err != nil {
			return nil, err
		}
		list := selectPages(result)
		if list == nil {
			return nil, fmt.Errorf("inventory API did not return %s", params.Get("list"))
		}
		for _, p := range list {
			if p.Title == "" || p.ID <= 0 || p.Missing || p.Invalid {
				return nil, fmt.Errorf("invalid page in %s response", params.Get("list"))
			}
			pages = append(pages, p.PageState)
		}
		if len(next) == 0 {
			return pages, nil
		}
		token := next[cursor]
		if token == "" || seen[token] || next["continue"] == "" || len(next) != 2 {
			return nil, fmt.Errorf("invalid %s continuation", params.Get("list"))
		}
		seen[token] = true
		params.Set(cursor, token)
		params.Set("continue", next["continue"])
	}
}

func (i PageInventory) Lookup(titles []string, withContent bool) (map[string]PageState, error) {
	const batchSize = 25
	pages := make(map[string]PageState, len(titles))
	for start := 0; start < len(titles); start += batchSize {
		end := start + batchSize
		if end > len(titles) {
			end = len(titles)
		}
		batch := titles[start:end]
		for _, t := range batch {
			if t == "" || strings.Contains(t, "|") {
				return nil, fmt.Errorf("invalid title %q", t)
			}
		}
		params := url.Values{"prop": {"info"}, "titles": {strings.Join(batch, "|")}}
		if withContent {
			params.Set("prop", "revisions")
			params.Set("rvprop", "content")
			params.Set("rvslots", "main")
		}
		result, next, err := i.query(params)
		if err != nil {
			return nil, err
		}
		if result.Pages == nil || len(next) != 0 {
			return nil, fmt.Errorf("incomplete page lookup")
		}
		normalized := make(map[string]string, len(result.Normalized))
		for _, n := range result.Normalized {
			if n.From == "" || n.To == "" || normalized[n.From] != "" {
				return nil, fmt.Errorf("invalid title normalization")
			}
			normalized[n.From] = n.To
		}
		byTitle := make(map[string]PageState)
		for _, p := range result.Pages {
			if _, duplicate := byTitle[p.Title]; duplicate || p.Title == "" || p.Invalid ||
				(!p.Missing && p.ID <= 0) || (p.Missing && p.ID > 0) {
				return nil, fmt.Errorf("invalid page lookup result for %q", p.Title)
			}
			if withContent && !p.Missing {
				if len(p.Revisions) != 1 || p.Revisions[0].Slots.Main.Content == nil {
					return nil, fmt.Errorf("missing revision content for %q", p.Title)
				}
				p.Content = p.Revisions[0].Slots.Main.Content
			}
			byTitle[p.Title] = p.PageState
		}
		for _, requested := range batch {
			canonical := requested
			if n, ok := normalized[canonical]; ok {
				canonical = n
			}
			p, ok := byTitle[canonical]
			if !ok {
				return nil, fmt.Errorf("page lookup omitted %q", requested)
			}
			pages[requested] = p
		}
	}
	return pages, nil
}
