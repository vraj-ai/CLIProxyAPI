package cliproxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers/gemini"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

func TestGeminiDiscoveryUsesPrefixedModelID(t *testing.T) {
	const modelID = "gemini-2.5-pro"
	const prefix = "fleet-grant-prefix-test"
	const grantID = prefix + "/" + modelID

	svc := &Service{cfg: &config.Config{}}
	auth := &coreauth.Auth{ID: t.Name(), Provider: "gemini", Prefix: prefix}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	svc.registerModelsForAuth(t.Context(), auth)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	gemini.NewGeminiAPIHandler(&handlers.BaseAPIHandler{}).GeminiModels(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("Gemini discovery status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var response struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode Gemini discovery response: %v", err)
	}
	names := make(map[string]int, len(response.Models))
	for _, model := range response.Models {
		names[model.Name]++
	}
	for _, id := range []string{grantID, modelID} {
		name := "models/" + id
		if count := names[name]; count != 1 {
			t.Errorf("Gemini discovery returned %d entries named %q, want 1", count, name)
		}
	}
}
