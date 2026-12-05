package route

import (
	"time"

	"github.com/metacubex/mihomo/component/nettype"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

type networkPayload struct {
	Kind    string `json:"kind"`
	Carrier string `json:"carrier"`
	// TTL is in seconds. 0 means the default (30 minutes), negative clears the
	// override and hands detection back to the core.
	TTL int `json:"ttl"`
}

func networkRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/", getNetwork)
	r.Put("/", putNetwork)
	r.Post("/", putNetwork)
	r.Delete("/", deleteNetwork)
	return r
}

func getNetwork(w http.ResponseWriter, r *http.Request) {
	render.JSON(w, r, nettype.Current())
}

func putNetwork(w http.ResponseWriter, r *http.Request) {
	var payload networkPayload
	if err := render.DecodeJSON(r.Body, &payload); err != nil {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, ErrBadRequest)
		return
	}

	ttl := time.Duration(payload.TTL) * time.Second
	if err := nettype.SetOverride(payload.Kind, payload.Carrier, ttl); err != nil {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, render.M{"message": err.Error()})
		return
	}

	render.JSON(w, r, nettype.Current())
}

func deleteNetwork(w http.ResponseWriter, r *http.Request) {
	nettype.ClearOverride()
	render.NoContent(w, r)
}
