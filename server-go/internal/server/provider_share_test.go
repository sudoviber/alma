package server

import (
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

func TestShareModels(t *testing.T) {
	v, _ := jsonx.Parse([]byte(`{"availableModels":[{"id":"opus","name":"Opus","capabilities":{"reasoning":true},"customHeaders":{"X-Key":"secret"}}]}`))
	row, _ := jsonx.AsObject(v)
	got, err := shareModels(row, []string{"opus", "typed-in"})
	if err != nil || len(got) != 2 || got[0].Name != "Opus" || string(got[0].Capabilities) != `{"reasoning":true}` || got[1].Name != "typed-in" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := shareModels(row, nil); err == nil {
		t.Fatal("a share without a model")
	}
}
