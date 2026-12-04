package gamesubs

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Client combines Xbox Game Pass and PlayStation Plus fetchers behind one
// CatalogFetcher interface, running both services concurrently when requested.
type Client struct {
	Xbox *XboxClient
	PS   *PSClient
}

// NewClient constructs a composite Game Subscriptions client.
func NewClient() *Client {
	hc := &http.Client{Timeout: 20 * time.Second}
	return &Client{
		Xbox: NewXboxClient(hc),
		PS:   NewPSClient(hc),
	}
}

// FetchSnapshot fetches the requested service(s) concurrently. When both
// services are requested and one fails, returns the other's sections with a
// warning instead of discarding everything; if all requested services fail,
// returns an error.
func (c *Client) FetchSnapshot(ctx context.Context, req FetchRequest) (*Snapshot, error) {
	wantXbox, wantPS := requestedServices(req.Services, req.List)
	if !wantXbox && !wantPS {
		return &Snapshot{Sections: map[string][]Game{}}, nil
	}

	var (
		xboxSec map[string][]Game
		psSec   map[string][]Game
		xboxErr error
		psErr   error
		wg      sync.WaitGroup
	)

	if wantXbox && c.Xbox != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			xboxSec, xboxErr = c.Xbox.Fetch(ctx, req)
		}()
	}
	if wantPS && c.PS != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			psSec, psErr = c.PS.Fetch(ctx, req)
		}()
	}
	wg.Wait()

	snap := &Snapshot{Sections: map[string][]Game{}}
	for k, v := range xboxSec {
		snap.Sections[k] = v
	}
	for k, v := range psSec {
		snap.Sections[k] = v
	}

	if wantXbox && wantPS {
		if xboxErr != nil && psErr != nil {
			return nil, fmt.Errorf("xbox failed (%v); playstation failed (%v)", xboxErr, psErr)
		}
		if xboxErr != nil {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("Xbox Game Pass unavailable: %v", xboxErr))
		}
		if psErr != nil {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("PlayStation Plus unavailable: %v", psErr))
		}
		return snap, nil
	}

	if wantXbox && xboxErr != nil {
		return nil, xboxErr
	}
	if wantPS && psErr != nil {
		return nil, psErr
	}
	return snap, nil
}

func requestedServices(services, list string) (wantXbox, wantPS bool) {
	if implied := ListService(list); implied != "" {
		return implied == ServiceXbox, implied == ServicePlayStation
	}
	switch services {
	case ServiceXbox:
		return true, false
	case ServicePlayStation:
		return false, true
	default:
		return true, true
	}
}
