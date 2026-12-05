package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yc-agent/internal/config"
	"yc-agent/internal/fakeserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestYcrashForwardUsesTheServersTLSSettings(t *testing.T) {
	for _, tt := range []struct {
		name      string
		useCA     bool
		verifySSL bool
		wantCode  int
	}{
		{"verified through caCertPath", true, true, 0},
		{"not verified, with verifySSL false", false, false, 0},
		{"refused with neither", false, true, -2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeserver.Start(t, fakeserver.Options{TLS: true})

			previous := config.GlobalConfig
			t.Cleanup(func() { config.GlobalConfig = previous })

			config.GlobalConfig.VerifySSL = tt.verifySSL
			config.GlobalConfig.CACertPath = ""
			config.GlobalConfig.HttpClientTimeout = config.Duration(10 * time.Second)

			if tt.useCA {
				config.GlobalConfig.CACertPath = srv.CACertPath()
			}

			request := httptest.NewRequest(http.MethodPost, "/action", strings.NewReader(`{"actions":[]}`))
			request.Header.Set("ycrash-forward", srv.URLFor(fakeserver.Attendance))

			writer := httptest.NewRecorder()
			resp := &ActionResponse{}

			NewServer("localhost", 0).handleYcrashForward(writer, request, resp)

			assert.Equal(t, tt.wantCode, resp.Code, resp.Msg)

			if tt.wantCode != 0 {
				assert.Contains(t, resp.Msg, "certificate")
				assert.Empty(t, srv.Requests())

				return
			}

			require.Len(t, srv.Requests(), 1, "the request reached the server")
			assert.Equal(t, srv.Requests()[0].Status, writer.Code, "and its reply came back")
		})
	}
}

func TestYcrashForwardWithAnUnreadableCASendsNothing(t *testing.T) {
	srv := fakeserver.Start(t, fakeserver.Options{TLS: true})

	previous := config.GlobalConfig
	t.Cleanup(func() { config.GlobalConfig = previous })

	config.GlobalConfig.VerifySSL = true
	config.GlobalConfig.CACertPath = filepath.Join(t.TempDir(), "absent.pem")

	request := httptest.NewRequest(http.MethodPost, "/action", strings.NewReader(`{"actions":[]}`))
	request.Header.Set("ycrash-forward", srv.URLFor(fakeserver.Attendance))

	resp := &ActionResponse{}
	NewServer("localhost", 0).handleYcrashForward(httptest.NewRecorder(), request, resp)

	assert.Equal(t, -1, resp.Code, "the request is not built, as for a forward URL that does not parse")
	assert.Contains(t, resp.Msg, "absent.pem")
	assert.Empty(t, srv.Requests())
}
