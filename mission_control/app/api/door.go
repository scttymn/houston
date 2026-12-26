package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"

	"github.com/scttymn/houston/mission_control/app/models"
)

const MaxBody = 64 << 10

type Door struct {
	DB          *db.DB
	RunnerToken string
}

func (d Door) Pipeline() web.Pipeline {
	return web.Pipeline{web.AcceptJSON, refuseTunnel, d.authenticate, d.requireSetup}
}

func refuseTunnel(w http.ResponseWriter, r *http.Request) error {
	if r.Header.Get("Cf-Ray") != "" || r.Header.Get("Cf-Connecting-Ip") != "" {
		w.WriteHeader(http.StatusNotFound)
	}
	return nil
}

func (d Door) authenticate(w http.ResponseWriter, r *http.Request) error {
	given, _ := web.BearerToken(r)
	if len(d.RunnerToken) < 32 || subtle.ConstantTimeCompare([]byte(given), []byte(d.RunnerToken)) != 1 {
		return web.Status(http.StatusUnauthorized, errors.New("the runner token is missing or wrong"))
	}
	return nil
}

func (d Door) requireSetup(w http.ResponseWriter, r *http.Request) error {
	connected, err := models.New(d.DB.Read).InstallationConnected(r.Context())
	if err != nil || !connected {
		return web.Status(http.StatusConflict, errors.New("finish setup in Mission Control first"))
	}
	return nil
}

type Body map[string]json.RawMessage

func readBody(r *http.Request, limit int64) (Body, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, web.Status(http.StatusBadRequest, fmt.Errorf("the request's body couldn't be read: %w", err))
	}
	if int64(len(data)) > limit {
		return nil, web.Status(http.StatusRequestEntityTooLarge, fmt.Errorf("the request is larger than %d KiB", limit>>10))
	}
	var body Body
	if err := json.Unmarshal(data, &body); err != nil || body == nil {
		return nil, web.Status(http.StatusBadRequest, errors.New("the request isn't JSON"))
	}
	return body, nil
}
