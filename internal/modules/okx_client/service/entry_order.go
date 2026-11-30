package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type EntryOrder struct {
	ClientID, OrderID, InstID, Side, PosSide, Mode, Type, State, LastTradeID string
	Size, FilledSize, AvgPrice                                               float64
	ReduceOnly                                                               bool
	CreatedAt, FilledAt                                                      time.Time
}

func (c *Client) EntryAccountFingerprint() string {
	if c.apiKey == "" || c.apiSecret == "" || c.passph == "" {
		return ""
	}
	h := sha256.Sum256([]byte(c.apiKey))
	return hex.EncodeToString(h[:])
}

func (c *Client) LookupEntryOrder(ctx context.Context, instID, clientID string) (EntryOrder, error) {
	path := "/api/v5/trade/order?instId=" + url.QueryEscape(instID) + "&clOrdId=" + url.QueryEscape(clientID)
	resp, err := c.http.Do(c.generateRequest(ctx, http.MethodGet, path, ""))
	if err != nil {
		return EntryOrder{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return EntryOrder{}, fmt.Errorf("entry lookup HTTP %d", resp.StatusCode)
	}

	var response struct {
		Code string `json:"code"`
		Data []struct {
			ClientID    string `json:"clOrdId"`
			OrderID     string `json:"ordId"`
			InstID      string `json:"instId"`
			Side        string `json:"side"`
			PosSide     string `json:"posSide"`
			Mode        string `json:"tdMode"`
			Type        string `json:"ordType"`
			State       string `json:"state"`
			LastTradeID string `json:"tradeId"`
			Size        string `json:"sz"`
			FilledSize  string `json:"accFillSz"`
			AvgPrice    string `json:"avgPx"`
			ReduceOnly  string `json:"reduceOnly"`
			CreatedAt   string `json:"cTime"`
			FilledAt    string `json:"fillTime"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return EntryOrder{}, err
	}
	if response.Code != "0" || len(response.Data) != 1 {
		return EntryOrder{}, fmt.Errorf("entry order unavailable: code=%s", response.Code)
	}
	d := response.Data[0]
	if d.ClientID != clientID || d.InstID != instID || d.OrderID == "" {
		return EntryOrder{}, fmt.Errorf("entry lookup returned a different order")
	}
	size, err := strconv.ParseFloat(d.Size, 64)
	if err != nil {
		return EntryOrder{}, fmt.Errorf("invalid entry order size")
	}
	filled, err := strconv.ParseFloat(d.FilledSize, 64)
	if err != nil {
		return EntryOrder{}, fmt.Errorf("invalid entry filled size")
	}
	reduce, err := strconv.ParseBool(d.ReduceOnly)
	if err != nil {
		return EntryOrder{}, fmt.Errorf("unknown entry reduce-only mode")
	}
	price, _ := strconv.ParseFloat(d.AvgPrice, 64)
	return EntryOrder{ClientID: d.ClientID, OrderID: d.OrderID, InstID: d.InstID,
		Side: d.Side, PosSide: d.PosSide, Mode: d.Mode, Type: d.Type, State: d.State,
		LastTradeID: d.LastTradeID, Size: size, FilledSize: filled, AvgPrice: price, ReduceOnly: reduce,
		CreatedAt: entryTimestamp(d.CreatedAt), FilledAt: entryTimestamp(d.FilledAt)}, nil
}

func entryTimestamp(ms string) time.Time {
	epoch, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || epoch <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(epoch).UTC()
}
