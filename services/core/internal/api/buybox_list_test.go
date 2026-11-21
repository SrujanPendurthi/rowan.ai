package api

import (
	"rowan.ai/rowan/services/core/internal/ledger"
	"testing"
	"time"
)

func TestListBuyBoxes(t *testing.T) {
	e := newEnv(t)
	_, _, a := e.tenant(ledger.Solo)
	_, _, b := e.tenant(ledger.Solo)
	old := e.buyBox(a, "old")
	e.advance(time.Second)
	newest := e.buyBox(a, "new")
	e.buyBox(b, "other")
	rec := e.do("GET", "/v1/buy-boxes", a, "", nil)
	wantStatus(t, rec, 200)
	list := decode(t, rec)["buy_boxes"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["id"] != newest || list[1].(map[string]any)["id"] != old {
		t.Fatalf("wrong list: %v", list)
	}
	_, _, empty := e.tenant(ledger.Solo)
	rec = e.do("GET", "/v1/buy-boxes", empty, "", nil)
	wantStatus(t, rec, 200)
	if rec.Body.String() != `{"buy_boxes":[]}` {
		t.Fatalf("empty list: %s", rec.Body.String())
	}
}
