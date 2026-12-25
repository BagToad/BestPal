package vending

import (
	"strings"

	"gamerpal/internal/database"
	copilot "github.com/github/copilot-sdk/go"
)

type historyQuery struct {
	Name string `json:"name,omitempty" jsonschema:"Exact thing name, case insensitive. Omit for all things."`
}

type offerFigures struct {
	Name         string `json:"name"`
	Price        *int   `json:"price"`
	ModifierWeek bool   `json:"modifier_week"`
	Stock        int    `json:"stock"`
	Sold         int    `json:"sold"`
}

type pastOffer struct {
	offerFigures
	WeeksAgo *int   `json:"weeks_ago"`
	Code     string `json:"code"`
}

type priceTotals struct {
	offerFigures
	Offers     int  `json:"offers"`
	Sellouts   int  `json:"sellouts"`
	CoinsSpent *int `json:"coins_spent"`
}

func priceHistory(weeks []database.VendingWeek, name string) []pastOffer {
	name = database.NormalizeScoreItemName(name)
	offers := []pastOffer{}
	for i, week := range weeks {
		for j, sale := range week.Sales {
			if sale.Stock == 0 || !safeText(sale.Name) {
				continue
			}
			item := database.NormalizeScoreItemName(sale.Name)
			if item == "" || (name != "" && !strings.EqualFold(name, item)) {
				continue
			}
			offer := pastOffer{Code: codes[j], offerFigures: offerFigures{
				Name: item, ModifierWeek: !week.Regular, Stock: sale.Stock, Sold: sale.Sold,
			}}
			if !week.Undated {
				offer.WeeksAgo = new(i + 1)
			}
			if sale.Price > 0 {
				offer.Price = new(sale.Price)
			}
			offers = append(offers, offer)
		}
	}
	return offers
}

func salesByPrice(offers []pastOffer) []priceTotals {
	type key struct {
		name     string
		price    int
		modifier bool
	}
	index := make(map[key]int)
	totals := []priceTotals{}
	for _, o := range offers {
		k := key{name: strings.ToLower(o.Name), modifier: o.ModifierWeek}
		if o.Price != nil {
			k.price = *o.Price
		}
		i, ok := index[k]
		if !ok {
			i = len(totals)
			index[k] = i
			totals = append(totals, priceTotals{offerFigures: offerFigures{
				Name: o.Name, Price: o.Price, ModifierWeek: o.ModifierWeek,
			}})
		}
		row := &totals[i]
		row.Offers++
		row.Stock += o.Stock
		row.Sold += o.Sold
		if o.Sold == o.Stock {
			row.Sellouts++
		}
		if k.price > 0 {
			row.CoinsSpent = new(row.Sold * k.price)
		}
	}
	return totals
}

// Read only the draft's snapshot. A retry sees the same history as the first request.
func historyTools(weeks []database.VendingWeek) []copilot.Tool {
	prices := copilot.DefineTool("price_history",
		"Get actual offers from the last eight scheduled weeks, newest first: thing, shelf, unit price, stock and sold. Null price or age means unknown.",
		func(q historyQuery, _ copilot.ToolInvocation) ([]pastOffer, error) {
			return priceHistory(weeks, q.Name), nil
		})
	sales := copilot.DefineTool("sales_by_price",
		"Compare offers, units stocked and sold, sellouts and coins spent per thing at each price. Modifier weeks are separate. Null prices and coin totals are unknown.",
		func(q historyQuery, _ copilot.ToolInvocation) ([]priceTotals, error) {
			return salesByPrice(priceHistory(weeks, q.Name)), nil
		})
	prices.SkipPermission = true
	sales.SkipPermission = true
	return []copilot.Tool{prices, sales}
}
