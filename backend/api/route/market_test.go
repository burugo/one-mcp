package route

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"one-mcp/backend/common"
	"one-mcp/backend/library/proxy"
	"one-mcp/backend/model"
	"one-mcp/backend/service"

	"github.com/gin-gonic/gin"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func marketRouter(t *testing.T) *gin.Engine {
	t.Helper()
	originalPath, originalRedis := common.SQLitePath, common.RedisEnabled
	common.SQLitePath = filepath.Join(t.TempDir(), "installed.db")
	common.RedisEnabled = false
	t.Cleanup(func() {
		common.SQLitePath, common.RedisEnabled = originalPath, originalRedis
	})
	require.NoError(t, model.InitDB())
	router := gin.New()
	SetApiRouter(router)
	return router
}

func marketUser(t *testing.T, name string, role int) (*model.User, string) {
	t.Helper()
	user := &model.User{Username: "test-" + name, Role: role, Status: common.UserStatusEnabled}
	require.NoError(t, model.UserDB.Save(user))
	token, err := service.GenerateToken(user)
	require.NoError(t, err)
	return user, token
}

func marketRequest(router *gin.Engine, token, method, path string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, body)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func TestMarketConfigurationRequiresCurrentAdmin(t *testing.T) {
	router := marketRouter(t)
	installed := &model.MCPService{Name: "private-package", Enabled: true}
	require.NoError(t, model.CreateService(installed))
	statusPath := "/api/mcp_market/install_status/" + strconv.FormatInt(installed.ID, 10)
	for _, test := range []struct {
		name   string
		role   int
		status int
	}{
		{"anonymous", common.RoleGuestUser, http.StatusUnauthorized},
		{"user", common.RoleCommonUser, http.StatusForbidden},
		{"demoted", common.RoleAdminUser, http.StatusForbidden},
		{"disabled", common.RoleAdminUser, http.StatusUnauthorized},
		{"admin", common.RoleAdminUser, http.StatusOK},
		{"root", common.RoleRootUser, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			var token string
			if test.role != common.RoleGuestUser {
				var user *model.User
				user, token = marketUser(t, test.name, test.role)
				switch test.name {
				case "demoted":
					user.Role = common.RoleCommonUser
					require.NoError(t, user.Update(false))
				case "disabled":
					user.Status = common.UserStatusDisabled
					require.NoError(t, user.Update(false))
				}
			}
			status := marketRequest(router, token, http.MethodGet, statusPath, nil)
			assert.Equal(t, test.status, status.Code)
			details := marketRequest(router, token, http.MethodGet, "/api/mcp_market/package_details", nil)
			if test.status == http.StatusOK {
				assert.Contains(t, status.Body.String(), installed.Name)
				assert.Equal(t, http.StatusBadRequest, details.Code)
			} else {
				assert.NotContains(t, status.Body.String(), installed.Name)
				assert.Equal(t, test.status, details.Code)
				updatePath := "/api/mcp_services/" + strconv.FormatInt(installed.ID, 10)
				update := marketRequest(router, token, http.MethodPut, updatePath, strings.NewReader("{}"))
				assert.Equal(t, test.status, update.Code)
			}
		})
	}
}

func TestAdminCanReadNPMPackageDetails(t *testing.T) {
	if os.Getenv("TEST_NPM_PACKAGE_DETAILS") != "true" {
		t.Skip("requires npm registry access")
	}
	router := marketRouter(t)
	_, token := marketUser(t, "admin", common.RoleAdminUser)
	path := "/api/mcp_market/package_details?package_manager=npm&package_name=is-number"
	recorder := marketRequest(router, token, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), "is-number")
}

func TestHealthCheckRestrictsDiagnostics(t *testing.T) {
	router := marketRouter(t)
	installed := &model.MCPService{Name: "private-service", Enabled: true, Type: "test"}
	require.NoError(t, model.CreateService(installed))
	broken := &model.MCPService{Name: "broken", Enabled: true, Type: model.ServiceTypeStdio, SourcePackageName: "private-source"}
	require.NoError(t, model.CreateService(broken))
	t.Cleanup(func() {
		for _, id := range []int64{installed.ID, broken.ID} {
			assert.NoError(t, proxy.GetServiceManager().UnregisterService(context.Background(), id))
		}
	})
	path := "/api/mcp_services/" + strconv.FormatInt(installed.ID, 10) + "/health/check"
	brokenPath := "/api/mcp_services/" + strconv.FormatInt(broken.ID, 10) + "/health/check"
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
		_, token := marketUser(t, strconv.Itoa(role), role)
		recorder := marketRequest(router, token, http.MethodPost, path, nil)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var response struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		assert.Equal(t, string(proxy.StatusHealthy), response.Data["health_status"])
		failure := marketRequest(router, token, http.MethodPost, brokenPath, nil)
		require.Equal(t, http.StatusInternalServerError, failure.Code)
		if role == common.RoleAdminUser {
			assert.Contains(t, failure.Body.String(), "private-source")
			assert.Equal(t, installed.Name, response.Data["service_name"])
			assert.NotEmpty(t, response.Data["health_details"])
		} else {
			assert.NotContains(t, failure.Body.String(), "private-source")
			assert.NotContains(t, response.Data, "health_details")
			assert.NotContains(t, response.Data, "service_name")
		}
	}
}

func TestPrivateSourceStaysOutOfAnalyticsAndGroups(t *testing.T) {
	router := marketRouter(t)
	_, token := marketUser(t, "member", common.RoleCommonUser)
	installed := &model.MCPService{
		Name:              "git+https:-private-user@example.test-repo?token=private-key",
		DisplayName:       "git+https://private-user@example.test/repo?token=private-key",
		SourcePackageName: "git+https://private-user@example.test/repo?token=private-key",
		Enabled:           true,
	}
	require.NoError(t, model.CreateService(installed))
	id := strconv.FormatInt(installed.ID, 10)
	for _, path := range []string{"/api/analytics/services/utilization", "/api/analytics/services/metrics?service_id=" + id} {
		recorder := marketRequest(router, token, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.Contains(t, recorder.Body.String(), "example.test")
		assert.NotContains(t, recorder.Body.String(), "private-")
	}
	body := strings.NewReader(`{"name":"demo","display_name":"Demo","service_ids_json":"[` + id + `]"}`)
	created := marketRequest(router, token, http.MethodPost, "/api/groups", body)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	assert.NotContains(t, created.Body.String(), "private-")
	var response struct {
		Data model.MCPServiceGroup `json:"data"`
	}
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &response))
	require.Equal(t, []int64{installed.ID}, response.Data.GetServiceIDs())
	proxy.GetToolsCacheManager().SetServiceTools(installed.ID, &proxy.ToolsCacheEntry{Tools: []mcp.Tool{{Name: "example"}}})
	t.Cleanup(func() { proxy.GetToolsCacheManager().DeleteServiceTools(installed.ID) })
	path := "/api/groups/" + strconv.FormatInt(response.Data.ID, 10) + "/export"
	exported := marketRequest(router, token, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusConflict, exported.Code)
	assert.NotContains(t, exported.Body.String(), "private-")
}

func TestInstalledServicesRestrictsCredentialsToAdmins(t *testing.T) {
	router := marketRouter(t)

	installed := &model.MCPService{
		Name:                  "example",
		DisplayName:           "Example Service",
		Enabled:               true,
		RPDLimit:              12,
		Command:               "https://example.test/mcp?key=private-url",
		ArgsJSON:              `["--token","private-arg"]`,
		HeadersJSON:           `{"Authorization":"Bearer private-header"}`,
		DefaultEnvsJSON:       `{"API_KEY":"private-env"}`,
		ClientConfigTemplates: `{"client":"private-template"}`,
		RequiredEnvVarsJSON:   `[{"default_value":"private-default"}]`,
	}
	require.NoError(t, model.CreateService(installed))
	require.NoError(t, model.CreateService(&model.MCPService{
		Name: "disabled", OrderNum: 1, DefaultEnvsJSON: `{"KEY":"private-disabled"}`,
	}))
	privateSource := &model.MCPService{
		Name:              "https:-example.test-tool.whl?key=private-source",
		SourcePackageName: "https://example.test/tool.whl?key=private-source",
		DisplayName:       "Private Source",
		Enabled:           true,
		OrderNum:          2,
	}
	require.NoError(t, model.CreateService(privateSource))
	gitSource := &model.MCPService{
		Name:              "git+https:-example.test-org-tool#main",
		SourcePackageName: "git+https://example.test/org/tool#main",
		Enabled:           true,
		OrderNum:          3,
	}
	require.NoError(t, model.CreateService(gitSource))
	option := &model.ConfigService{ServiceID: installed.ID, Key: "API_KEY", Type: model.ConfigTypeSecret}
	require.NoError(t, model.CreateConfigOption(option))
	proxy.GetHealthCacheManager().SetServiceHealth(installed.ID, &proxy.ServiceHealth{
		Status:       proxy.StatusUnhealthy,
		ErrorMessage: "request failed: private-error",
	})
	t.Cleanup(func() { proxy.GetHealthCacheManager().DeleteServiceHealth(installed.ID) })

	for _, test := range []struct {
		name       string
		role       int
		query      string
		demote     bool
		wantConfig bool
	}{
		{name: "anonymous"},
		{name: "user", role: common.RoleCommonUser},
		{name: "group picker", role: common.RoleCommonUser, query: "?enabled=true"},
		{name: "demoted", role: common.RoleAdminUser, demote: true},
		{name: "admin", role: common.RoleAdminUser, wantConfig: true},
		{name: "root", role: common.RoleRootUser, wantConfig: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var token string
			if test.role != common.RoleGuestUser {
				var user *model.User
				user, token = marketUser(t, test.name, test.role)
				if test.demote {
					user.Role = common.RoleCommonUser
					require.NoError(t, user.Update(false))
				}
				require.NoError(t, model.SaveUserConfig(&model.UserConfig{
					UserID: user.ID, ServiceID: installed.ID, ConfigID: option.ID, Value: "private-" + test.name,
				}))
			}
			recorder := marketRequest(router, token, http.MethodGet, "/api/mcp_market/installed"+test.query, nil)
			if test.role == common.RoleGuestUser {
				require.Equal(t, http.StatusUnauthorized, recorder.Code)
				return
			}
			require.Equal(t, http.StatusOK, recorder.Code)
			var response struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			if test.query == "?enabled=true" {
				require.Len(t, response.Data, 3)
			} else {
				require.Len(t, response.Data, 4)
				assert.Equal(t, false, response.Data[1]["Enabled"])
			}
			sourceItem := response.Data[len(response.Data)-2]
			assert.Equal(t, float64(privateSource.ID), sourceItem["id"])
			assert.Equal(t, privateSource.DisplayName, sourceItem["display_name"])
			gitItem := response.Data[len(response.Data)-1]
			assert.Equal(t, float64(gitSource.ID), gitItem["id"])
			assert.Equal(t, true, gitItem["proxy_config_blocked"])
			item := response.Data[0]
			assert.Equal(t, float64(installed.ID), item["id"])
			assert.Equal(t, installed.Name, item["name"])
			assert.Equal(t, installed.DisplayName, item["display_name"])
			assert.Equal(t, true, item["Enabled"])
			assert.Equal(t, float64(12), item["rpd_limit"])
			assert.Equal(t, float64(12), item["remaining_requests"])
			assert.Equal(t, string(proxy.StatusUnhealthy), item["health_status"])
			if !test.wantConfig {
				assert.Empty(t, gitItem["name"])
				assert.Equal(t, "git+https://example.test/org/tool", gitItem["display_name"])
				assert.NotContains(t, recorder.Body.String(), "private-")
				assert.NotContains(t, item, "env_vars")
				return
			}
			assert.Equal(t, gitSource.Name, gitItem["name"])
			assert.Equal(t, privateSource.Name, sourceItem["name"])
			assert.Equal(t, installed.Command, item["command"])
			assert.Equal(t, installed.ArgsJSON, item["args_json"])
			assert.Equal(t, installed.HeadersJSON, item["headers_json"])
			assert.Equal(t, installed.DefaultEnvsJSON, item["default_envs_json"])
			assert.Equal(t, map[string]any{"API_KEY": "private-" + test.name}, item["env_vars"])
			assert.Contains(t, item["health_details"], "private-error")
		})
	}
}
