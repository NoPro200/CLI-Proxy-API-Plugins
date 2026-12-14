package management

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	authpkg "github.com/trungking/cpa-plugin-venice/internal/auth"
	"github.com/trungking/cpa-plugin-venice/internal/monitor"
)

const (
	accountsPath     = "/plugins/venice/accounts"
	accountsJSONPath = "/plugins/venice/accounts.json"
	realtimePath     = "/plugins/venice/realtime"
	realtimeJSONPath = "/plugins/venice/realtime.json"
	loginPath        = "/cpa-plugin-venice-login"
	resourcePath     = "/accounts"
	resourceRealtime = "/realtime"
	resourceLogin    = "/login"
)

type HostClient interface {
	ListAuths(context.Context) ([]pluginapi.HostAuthFileEntry, error)
	GetAuth(context.Context, string) (pluginapi.HostAuthGetResponse, error)
	SaveAuth(context.Context, string, json.RawMessage) (pluginapi.HostAuthSaveResponse, error)
	HTTPClient() pluginapi.HostHTTPClient
}

type Provider struct{}

type accountSummary struct {
	ID                     string         `json:"id,omitempty"`
	AuthIndex              string         `json:"auth_index,omitempty"`
	Name                   string         `json:"name,omitempty"`
	Label                  string         `json:"label,omitempty"`
	Email                  string         `json:"email,omitempty"`
	Status                 string         `json:"status,omitempty"`
	StatusMessage          string         `json:"status_message,omitempty"`
	Disabled               bool           `json:"disabled,omitempty"`
	Unavailable            bool           `json:"unavailable,omitempty"`
	RuntimeOnly            bool           `json:"runtime_only,omitempty"`
	Source                 string         `json:"source,omitempty"`
	Success                int64          `json:"success,omitempty"`
	Failed                 int64          `json:"failed,omitempty"`
	LastRefresh            string         `json:"last_refresh,omitempty"`
	NextRetryAfter         string         `json:"next_retry_after,omitempty"`
	UpdatedAt              string         `json:"updated_at,omitempty"`
	AuthorizationExpiresAt string         `json:"authorization_expires_at,omitempty"`
	AccountPlan            string         `json:"account_plan,omitempty"`
	QuotaCheckedAt         string         `json:"quota_checked_at,omitempty"`
	Quota                  map[string]any `json:"quota,omitempty"`
}

func New() *Provider { return &Provider{} }

func (p *Provider) RegisterManagement(context.Context, pluginapi.ManagementRegistrationRequest) (pluginapi.ManagementRegistrationResponse, error) {
	return pluginapi.ManagementRegistrationResponse{
		Routes: []pluginapi.ManagementRoute{{
			Method:      http.MethodGet,
			Path:        accountsPath,
			Description: "Venice account quota and status summary.",
			Handler:     p,
		}, {
			Method:      http.MethodGet,
			Path:        accountsJSONPath,
			Description: "Venice account quota and status summary as JSON.",
			Handler:     p,
		}, {
			Method:      http.MethodGet,
			Path:        realtimePath,
			Description: "Venice realtime request monitor.",
			Handler:     p,
		}, {
			Method:      http.MethodGet,
			Path:        realtimeJSONPath,
			Description: "Venice realtime request monitor as JSON.",
			Handler:     p,
		}, {
			Method:      http.MethodGet,
			Path:        loginPath,
			Description: "Venice cookie login form.",
			Handler:     p,
		}, {
			Method:      http.MethodPost,
			Path:        loginPath,
			Description: "Validate and save a Venice cookie.",
			Handler:     p,
		}},
		Resources: []pluginapi.ResourceRoute{{
			Path:        resourcePath,
			Menu:        "Venice Accounts",
			Description: "Venice account quota and status summary.",
			Handler:     p,
		}, {
			Path:        resourceRealtime,
			Description: "Venice realtime request monitor.",
			Handler:     p,
		}, {
			Path:        resourceLogin,
			Description: "Venice cookie login form.",
			Handler:     p,
		}},
	}, nil
}

func (p *Provider) HandleManagement(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	return p.HandleManagementWithHost(ctx, req, nil)
}

func (p *Provider) HandleManagementWithHost(ctx context.Context, req pluginapi.ManagementRequest, host HostClient) (pluginapi.ManagementResponse, error) {
	if isResourcePath(req.Path) {
		return resourceResponse(req), nil
	}
	if isLoginPath(req.Path) {
		if strings.EqualFold(req.Method, http.MethodPost) {
			return p.saveLogin(ctx, req, host), nil
		}
		return loginFormResponse(loginInputFromQuery(req.Query), ""), nil
	}
	if isRealtimePath(req.Path) {
		snapshot := monitor.SnapshotPage(queryInt(req.Query, "page_size", queryInt(req.Query, "rows", 50)), queryInt(req.Query, "page", 1), queryBool(req.Query, "failed"), req.Query.Get("masked") != "0")
		if wantsJSON(req) {
			return jsonResponse(http.StatusOK, snapshot), nil
		}
		return realtimeHTMLResponse(), nil
	}
	accounts, err := p.accounts(ctx, host, req.Query.Get("refresh") == "1")
	if err != nil {
		return jsonResponse(http.StatusBadGateway, map[string]any{"error": err.Error()}), nil
	}
	if wantsJSON(req) {
		return jsonResponse(http.StatusOK, map[string]any{"provider": authpkg.ProviderKey, "accounts": accounts}), nil
	}
	return htmlResponse(accounts), nil
}

// The host serves /v0/resource/plugins/... without a management key and with
// CORS "*", so resource requests only get static pages. Those pages load data
// from the /v0/management routes, which do check the key.
func isResourcePath(path string) bool {
	return strings.HasPrefix(strings.TrimSpace(path), "/v0/resource/")
}

func resourceResponse(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	path := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	switch {
	case strings.HasSuffix(path, resourceLogin):
		return loginFormResponse(loginInputFromQuery(req.Query), "")
	case strings.HasSuffix(path, resourceRealtime):
		return realtimeHTMLResponse()
	case strings.HasSuffix(path, resourcePath):
		return accountsShellResponse()
	default:
		return jsonResponse(http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

// managementKeyForm and managementKeyScript let resource pages call the
// management routes with a key the user enters once per browser tab. A
// rejected key is dropped right away, so one wrong key costs one failed
// attempt instead of feeding the host's five-strikes IP ban.
const managementKeyForm = `<style>.venice-key{display:flex;flex-wrap:wrap;gap:8px;align-items:center;margin:16px 0;padding:12px;border:1px solid #4776a8;border-radius:9px;background:#151b2a}.venice-key.hidden{display:none}.venice-key label{width:100%;font-weight:800}.venice-key input{flex:1;min-width:220px;width:auto;border:1px solid #354156;background:#0c1220;color:#f4f7fb;border-radius:8px;padding:8px}.venice-key button{border:1px solid #4776a8;background:#2f94ff;color:#fff;border-radius:8px;padding:8px 14px;font-weight:800;cursor:pointer}.venice-key span{width:100%;color:#ff9faa}</style><form id="venice-key-form" class="venice-key hidden"><label for="venice-key-input">CLIProxyAPI management key</label><input id="venice-key-input" type="password" autocomplete="off"><button type="submit">Use key</button><span id="venice-key-error"></span></form>`

const managementKeyScript = `var veniceKeyName="nopro200-venice-management-key",veniceOnKey=null;
function veniceKey(){try{return sessionStorage.getItem(veniceKeyName)||""}catch(e){return ""}}
function veniceSetKey(v){try{if(v){sessionStorage.setItem(veniceKeyName,v)}else{sessionStorage.removeItem(veniceKeyName)}}catch(e){}}
function veniceAskKey(msg){var f=document.getElementById("venice-key-form");if(!f)return;if(msg)document.getElementById("venice-key-error").textContent=msg;if(f.classList.contains("hidden")){f.classList.remove("hidden");document.getElementById("venice-key-input").focus()}}
async function veniceFetch(url,opts){var key=veniceKey();if(!key){veniceAskKey("");throw new Error("Enter the CLIProxyAPI management key to continue.")}opts=opts||{};var res=await fetch(url,Object.assign({},opts,{headers:Object.assign({},opts.headers||{},{"Authorization":"Bearer "+key}),cache:"no-store",credentials:"same-origin"}));if(res.status===401){veniceSetKey("");veniceAskKey("The management key was rejected.");throw new Error("The management key was rejected.")}return res}
(function(){var f=document.getElementById("venice-key-form");if(!f)return;f.addEventListener("submit",function(ev){ev.preventDefault();var input=document.getElementById("venice-key-input"),v=input.value.trim();if(!v)return;veniceSetKey(v);input.value="";document.getElementById("venice-key-error").textContent="";f.classList.add("hidden");if(veniceOnKey)veniceOnKey()})})();
`

func accountsShellResponse() pluginapi.ManagementResponse {
	var body strings.Builder
	body.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Venice Accounts</title>")
	body.WriteString("<style>:root{color-scheme:dark}body{margin:0;padding:24px;background:#101723;color:#e7eaf1;font-family:system-ui,-apple-system,Segoe UI,sans-serif}</style>")
	body.WriteString("</head><body><main>")
	body.WriteString(managementKeyForm)
	body.WriteString("<p id=\"venice-status\">Loading Venice accounts...</p></main><script>")
	body.WriteString(managementKeyScript)
	// The management route renders the page; location.search forwards ?refresh=1.
	body.WriteString(`(function(){function load(){veniceFetch("/v0/management/plugins/venice/accounts"+location.search).then(function(res){return res.text().then(function(text){if(!res.ok)throw new Error(text||("HTTP "+res.status));document.open();document.write(text);document.close()})}).catch(function(e){document.getElementById("venice-status").textContent=String(e&&e.message?e.message:e)})}veniceOnKey=load;load()})();`)
	body.WriteString("</script></body></html>")
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       []byte(body.String()),
	}
}

func isLoginPath(path string) bool {
	path = strings.TrimRight(strings.TrimSpace(path), "/")
	return strings.HasSuffix(path, loginPath) || strings.HasSuffix(path, resourceLogin)
}

func isRealtimePath(path string) bool {
	path = strings.TrimRight(strings.TrimSpace(path), "/")
	return strings.HasSuffix(path, realtimePath) ||
		strings.HasSuffix(path, realtimeJSONPath) ||
		strings.HasSuffix(path, resourceRealtime) ||
		strings.HasSuffix(path, resourceRealtime+".json")
}

type loginInput struct {
	Name   string
	Cookie string
	State  string
	// Account is the auth file of an existing account to log in again; empty adds a new account.
	Account string
}

func loginInputFromQuery(query url.Values) loginInput {
	return loginInput{State: strings.TrimSpace(query.Get("state")), Account: strings.TrimSpace(query.Get("account"))}
}

func (p *Provider) saveLogin(ctx context.Context, req pluginapi.ManagementRequest, host HostClient) pluginapi.ManagementResponse {
	in, errInput := parseLoginInput(req)
	if errInput != nil {
		return loginFormResponse(in, errInput.Error())
	}
	if host == nil || host.HTTPClient() == nil {
		return loginFormResponse(in, "CLIProxyAPI host callbacks are unavailable for saving Venice auth.")
	}
	storage := authpkg.Storage{Type: authpkg.StorageType, Cookie: authpkg.NormalizeCookieInput(in.Cookie)}
	if storage.Cookie == "" || !strings.Contains(storage.Cookie, "__client=") {
		return loginFormResponse(in, "Venice __client cookie is required.")
	}
	if errRefresh := authpkg.RefreshStorage(ctx, host.HTTPClient(), &storage); errRefresh != nil {
		return loginFormResponse(in, "Venice account validation failed: "+errRefresh.Error())
	}
	if in.Account != "" {
		return relogin(ctx, host, in, storage)
	}
	auth := authpkg.AuthData("", storage)
	fileName := auth.FileName
	if in.Name != "" {
		fileName = loginFileName(in.Name)
		auth.FileName = fileName
		auth.ID = fileName
	}
	in.Cookie = ""
	if in.State != "" {
		if !authpkg.CompleteLogin(in.State, auth) {
			return loginFormResponse(in, "Venice login session expired. Start Venice Provider Login again.")
		}
		return loginSuccessResponse(storage.Email, fileName)
	}
	saved, errSave := host.SaveAuth(ctx, fileName, auth.StorageJSON)
	if errSave != nil {
		return loginFormResponse(in, "Saving Venice auth failed: "+errSave.Error())
	}
	return loginSuccessResponse(storage.Email, saved.Name)
}

// relogin puts a fresh session into an existing account's auth file, so the
// host updates that account instead of adding a second one.
func relogin(ctx context.Context, host HostClient, in loginInput, fresh authpkg.Storage) pluginapi.ManagementResponse {
	entries, errList := host.ListAuths(ctx)
	if errList != nil {
		return loginFormResponse(in, "Listing Venice accounts failed: "+errList.Error())
	}
	var entry *pluginapi.HostAuthFileEntry
	for i := range entries {
		if looksLikeVeniceEntry(entries[i]) && (entries[i].Name == in.Account || entries[i].ID == in.Account) {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		return loginFormResponse(in, "Venice account "+in.Account+" was not found.")
	}
	old, errStorage := storageForEntry(ctx, host, entry.AuthIndex)
	if errStorage != nil || old == nil {
		return loginFormResponse(in, "Reading Venice account "+in.Account+" failed.")
	}
	if old.Email != "" && fresh.Email != "" && !strings.EqualFold(old.Email, fresh.Email) {
		return loginFormResponse(in, "This cookie belongs to "+fresh.Email+", not "+old.Email+". Sign in to Venice as "+old.Email+" and copy that cookie.")
	}
	// Keep the file's other fields (prefix, settings the host stored); the session fields come from the new cookie.
	fresh.Raw = old.Raw
	fresh.Prefix = firstNonEmpty(fresh.Prefix, old.Prefix)
	saveName := firstNonEmpty(entry.Name, entry.ID)
	auth := authpkg.AuthData(saveName, fresh)
	saved, errSave := host.SaveAuth(ctx, saveName, auth.StorageJSON)
	if errSave != nil {
		in.Cookie = ""
		return loginFormResponse(in, "Saving Venice auth failed: "+errSave.Error())
	}
	return loginSuccessResponse(firstNonEmpty(fresh.Email, old.Email), saved.Name)
}

func parseLoginInput(req pluginapi.ManagementRequest) (loginInput, error) {
	contentType := strings.ToLower(req.Headers.Get("Content-Type"))
	if strings.Contains(contentType, "application/json") {
		var payload struct {
			Name    string `json:"name"`
			Cookie  string `json:"cookie"`
			State   string `json:"state"`
			Account string `json:"account"`
		}
		if err := json.Unmarshal(req.Body, &payload); err != nil {
			return loginInputFromQuery(req.Query), fmt.Errorf("invalid JSON body")
		}
		return loginInput{
			Name:    strings.TrimSpace(payload.Name),
			Cookie:  strings.TrimSpace(payload.Cookie),
			State:   strings.TrimSpace(firstNonEmpty(payload.State, req.Query.Get("state"))),
			Account: strings.TrimSpace(firstNonEmpty(payload.Account, req.Query.Get("account"))),
		}, nil
	}
	values, err := url.ParseQuery(string(req.Body))
	if err != nil {
		return loginInputFromQuery(req.Query), fmt.Errorf("invalid form body")
	}
	in := loginInput{
		Name:    strings.TrimSpace(values.Get("name")),
		Cookie:  strings.TrimSpace(values.Get("cookie")),
		State:   strings.TrimSpace(firstNonEmpty(values.Get("state"), req.Query.Get("state"))),
		Account: strings.TrimSpace(firstNonEmpty(values.Get("account"), req.Query.Get("account"))),
	}
	if in.Cookie == "" {
		return in, fmt.Errorf("paste a Venice __client cookie or Cookie header")
	}
	return in, nil
}

func loginFileName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-", "@", "-", " ", "-", "\t", "-")
	value = strings.Trim(replacer.Replace(value), ".-")
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		out = "venice"
	}
	if !strings.HasSuffix(out, ".json") {
		out += ".json"
	}
	return out
}

func loginFormResponse(in loginInput, message string) pluginapi.ManagementResponse {
	var body strings.Builder
	body.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Venice Login</title>")
	body.WriteString("<style>:root{color-scheme:dark}*{box-sizing:border-box}body{margin:0;padding:24px;background:#101723;color:#e7eaf1;font-family:system-ui,-apple-system,Segoe UI,sans-serif}.wrap{max-width:980px;margin:0 auto}.panel{border:1px solid #293346;background:#151c2b;border-radius:10px;padding:22px}h1{font-size:22px;margin:0 0 14px}.hint{color:#a9b2c1;margin-bottom:18px;line-height:1.5}.authbox{border:1px dashed #3b465a;background:#232a39;border-radius:8px;padding:16px;margin:16px 0}.authbox .url{font-weight:900;overflow-wrap:anywhere;margin:8px 0 14px}.field{margin-top:14px}label{display:block;font-weight:800;margin-bottom:7px}input,textarea{width:100%;border:1px solid #354156;background:#0c1220;color:#f4f7fb;border-radius:8px;padding:11px;font:inherit}textarea{min-height:210px;resize:vertical;font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:13px}.err{display:inline-block;border:1px solid #7f3131;background:#381b21;color:#ffd5d5;border-radius:999px;padding:7px 11px;margin-bottom:12px}.actions{display:flex;gap:10px;align-items:center;flex-wrap:wrap;margin-top:18px}.btn,.linkbtn{border:1px solid #4776a8;background:#2f94ff;color:white;border-radius:11px;padding:10px 16px;font-weight:900;cursor:pointer;text-decoration:none}.linkbtn{background:#2a3345;color:#e7edf7}.status{margin-top:14px;color:#b8c6d8}.hidden{display:none}</style>")
	if in.Account != "" {
		body.WriteString("</head><body><main class=\"wrap\"><section class=\"panel\"><h1>Venice Re-login</h1>")
		body.WriteString("<p class=\"hint\">Account: <b>")
		body.WriteString(html.EscapeString(in.Account))
		body.WriteString("</b><br>Sign in to Venice as this account, then paste a fresh Clerk `__client` cookie or a full Cookie header here. The plugin checks that the cookie belongs to the same account and updates its auth file in place. Close the browser window afterwards without logging out, because logging out ends the session for CLIProxyAPI too.</p>")
	} else {
		body.WriteString("</head><body><main class=\"wrap\"><section class=\"panel\"><h1>Venice Provider Login</h1>")
		body.WriteString("<p class=\"hint\">Open Clerk for Venice, sign in if needed, then paste the Clerk `__client` cookie or a full Cookie header here. The plugin validates it, fetches the account email and quota, then saves the auth file.</p>")
	}
	body.WriteString("<div class=\"authbox\"><div>Authorization URL:</div><div class=\"url\">https://clerk.venice.ai/</div><a class=\"linkbtn\" href=\"https://clerk.venice.ai/\" target=\"_blank\" rel=\"noreferrer\">Open Clerk</a></div>")
	if strings.TrimSpace(message) != "" {
		body.WriteString("<div class=\"err\">")
		body.WriteString(html.EscapeString(message))
		body.WriteString("</div>")
	}
	body.WriteString("<form id=\"venice-login-form\" method=\"post\" action=\"/v0/management/cpa-plugin-venice-login\"><input type=\"hidden\" name=\"state\" value=\"")
	body.WriteString(html.EscapeString(in.State))
	body.WriteString("\">")
	if in.Account != "" {
		body.WriteString("<input type=\"hidden\" name=\"account\" value=\"")
		body.WriteString(html.EscapeString(in.Account))
		body.WriteString("\">")
	} else {
		body.WriteString("<div class=\"field\"><label for=\"name\">Name (optional)</label><input id=\"name\" name=\"name\" autocomplete=\"off\" value=\"")
		body.WriteString(html.EscapeString(in.Name))
		body.WriteString("\"></div>")
	}
	body.WriteString("<div class=\"field\"><label for=\"cookie\">Cookie</label><textarea id=\"cookie\" name=\"cookie\" spellcheck=\"false\">")
	body.WriteString(html.EscapeString(in.Cookie))
	body.WriteString("</textarea></div><div id=\"form-status\" class=\"status\"></div><div class=\"actions\"><button class=\"btn\" type=\"submit\">Save Venice Account</button></div></form>")
	body.WriteString(managementKeyForm)
	body.WriteString("<script>")
	body.WriteString(managementKeyScript)
	body.WriteString(`(function(){var form=document.getElementById("venice-login-form"),status=document.getElementById("form-status");function submit(){status.textContent="Validating Venice account...";veniceFetch("/v0/management/cpa-plugin-venice-login",{method:"POST",headers:{"Content-Type":"application/x-www-form-urlencoded"},body:new URLSearchParams(new FormData(form)).toString()}).then(function(res){return res.text().then(function(text){if(res.ok&&/<!doctype html/i.test(text)){document.open();document.write(text);document.close();return}throw new Error(text||("HTTP "+res.status))})}).catch(function(e){status.textContent=String(e&&e.message?e.message:e)})}veniceOnKey=submit;form.addEventListener("submit",function(ev){ev.preventDefault();submit()})})();`)
	body.WriteString("</script></section></main></body></html>")
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       []byte(body.String()),
	}
}

func loginSuccessResponse(email, fileName string) pluginapi.ManagementResponse {
	if email == "" {
		email = "Venice account"
	}
	var body strings.Builder
	body.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Venice Login Saved</title>")
	body.WriteString("<style>:root{color-scheme:dark}body{margin:0;padding:24px;background:#101723;color:#e7eaf1;font-family:system-ui,-apple-system,Segoe UI,sans-serif}.wrap{max-width:760px;margin:0 auto}.panel{border:1px solid #2d5d41;background:#142319;border-radius:10px;padding:22px}.ok{color:#8ef0a3;font-weight:900}.btn{display:inline-block;margin-top:16px;border:1px solid #4776a8;background:#213a58;color:#dbeafe;border-radius:11px;padding:10px 14px;font-weight:800;text-decoration:none}</style>")
	body.WriteString("</head><body><main class=\"wrap\"><section class=\"panel\"><h1 class=\"ok\">Venice account saved</h1><p>")
	body.WriteString(html.EscapeString(email))
	body.WriteString("</p><p>")
	body.WriteString(html.EscapeString(fileName))
	body.WriteString("</p><a class=\"btn\" href=\"accounts\">Open Venice Accounts</a></section></main></body></html>")
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       []byte(body.String()),
	}
}

func (p *Provider) accounts(ctx context.Context, host HostClient, refresh bool) ([]accountSummary, error) {
	if host == nil {
		return []accountSummary{}, nil
	}
	entries, err := host.ListAuths(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]accountSummary, 0, len(entries))
	for _, entry := range entries {
		if !looksLikeVeniceEntry(entry) {
			continue
		}
		summary := summaryFromEntry(entry)
		if entry.AuthIndex != "" {
			storage, errStorage := storageForEntry(ctx, host, entry.AuthIndex)
			if errStorage == nil && storage != nil {
				if refresh && host.HTTPClient() != nil && storage.Cookie != "" {
					if errRefresh := authpkg.RefreshStorage(ctx, host.HTTPClient(), storage); errRefresh != nil {
						summary.Status = "error"
						summary.StatusMessage = errRefresh.Error()
					} else {
						auth := authpkg.AuthData(firstNonEmpty(entry.Name, entry.ID), *storage)
						saveName := firstNonEmpty(entry.Name, auth.FileName)
						if _, errSave := host.SaveAuth(ctx, saveName, auth.StorageJSON); errSave != nil {
							summary.Status = "error"
							summary.StatusMessage = errSave.Error()
						}
					}
				}
				mergeStorage(&summary, *storage)
			}
		}
		if summary.Email == "" && summary.Label != "" {
			summary.Email = summary.Label
		}
		out = append(out, summary)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].Email+out[i].Name) < strings.ToLower(out[j].Email+out[j].Name)
	})
	return out, nil
}

func storageForEntry(ctx context.Context, host HostClient, authIndex string) (*authpkg.Storage, error) {
	resp, err := host.GetAuth(ctx, authIndex)
	if err != nil {
		return nil, err
	}
	return authpkg.ParseStorage(resp.JSON)
}

func looksLikeVeniceEntry(entry pluginapi.HostAuthFileEntry) bool {
	return strings.EqualFold(entry.Provider, authpkg.ProviderKey) ||
		strings.EqualFold(entry.Type, authpkg.ProviderKey) ||
		strings.Contains(strings.ToLower(entry.Name), "venice") ||
		strings.Contains(strings.ToLower(entry.ID), "venice")
}

func summaryFromEntry(entry pluginapi.HostAuthFileEntry) accountSummary {
	return accountSummary{
		ID:             entry.ID,
		AuthIndex:      entry.AuthIndex,
		Name:           entry.Name,
		Label:          entry.Label,
		Email:          entry.Email,
		Status:         entry.Status,
		StatusMessage:  entry.StatusMessage,
		Disabled:       entry.Disabled,
		Unavailable:    entry.Unavailable,
		RuntimeOnly:    entry.RuntimeOnly,
		Source:         entry.Source,
		Success:        entry.Success,
		Failed:         entry.Failed,
		LastRefresh:    timeString(entry.LastRefresh),
		NextRetryAfter: timeString(entry.NextRetryAfter),
		UpdatedAt:      timeString(entry.UpdatedAt),
	}
}

func mergeStorage(summary *accountSummary, storage authpkg.Storage) {
	if storage.Email != "" {
		summary.Email = storage.Email
	}
	if storage.AccountPlan != "" {
		summary.AccountPlan = storage.AccountPlan
	}
	if storage.AuthorizationExpiresAt != "" {
		summary.AuthorizationExpiresAt = storage.AuthorizationExpiresAt
	}
	if storage.QuotaCheckedAt != "" {
		summary.QuotaCheckedAt = storage.QuotaCheckedAt
	}
	if len(storage.Quota) > 0 {
		summary.Quota = storage.Quota
	}
}

func wantsJSON(req pluginapi.ManagementRequest) bool {
	if strings.HasSuffix(req.Path, ".json") || strings.Contains(req.Query.Get("format"), "json") {
		return true
	}
	return strings.Contains(strings.ToLower(req.Headers.Get("accept")), "application/json")
}

func jsonResponse(status int, value any) pluginapi.ManagementResponse {
	raw, _ := json.Marshal(value)
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:       raw,
	}
}

func realtimeHTMLResponse() pluginapi.ManagementResponse {
	var body strings.Builder
	body.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Venice Realtime</title>")
	body.WriteString("<style>:root{color-scheme:dark}*{box-sizing:border-box}body{font-family:system-ui,-apple-system,Segoe UI,sans-serif;margin:0;padding:24px;color:#e7eaf1;background:#101723;font-size:14px}.page{max-width:1680px;margin:0 auto}.bar{display:flex;align-items:center;justify-content:space-between;gap:14px;margin-bottom:18px}.title{display:flex;align-items:center;gap:10px}h1{font-size:18px;line-height:1.2;margin:0;font-weight:800}.count{background:#0f4777;color:#9bd0ff;border-radius:999px;padding:4px 9px;font-weight:800;font-size:12px}.actions{display:flex;gap:8px;align-items:center;flex-wrap:wrap}.seg{display:flex;border-radius:9px;overflow:hidden;background:#1e2634;border:1px solid #293346}.seg a,.seg span{display:flex;align-items:center;gap:8px;padding:8px 13px;color:#9da7b8;font-weight:800;font-size:12px;text-decoration:none}.seg .on{background:#12345a;color:#58a8ff}.seg .count{background:#3a4250;color:#f1f4f8;padding:2px 7px}.seg .on .count{background:#873d45;color:#ffb1b7}.btn,.select{border:1px solid #4776a8;background:#213a58;color:#dbeafe;border-radius:12px;padding:8px 13px;font-weight:800;text-decoration:none;white-space:nowrap;cursor:pointer}.btn:disabled{opacity:.45;cursor:not-allowed}.btn.off{border-color:#3a4659;background:#1e2634;color:#d9e1ed}.btn.fail{border-color:#8e3b4b;color:#ff9faa}.select{background:#1e2634}.pageinfo{color:#aeb6c3;font-weight:800;font-size:12px;padding:0 4px}.table{width:100%;border-collapse:separate;border-spacing:0 8px}.head th{background:#1e2634;border-top:1px solid #293346;border-bottom:1px solid #293346;padding:10px;text-align:left;color:#aeb6c3;font-size:12px;text-transform:uppercase}.head th:first-child{border-left:1px solid #293346;border-radius:9px 0 0 9px}.head th:last-child{border-right:1px solid #293346;border-radius:0 9px 9px 0}.row td{background:#151b2a;border-top:1px solid #293346;border-bottom:1px solid #293346;padding:17px 10px;vertical-align:middle}.row td:first-child{border-left:1px solid #293346;border-radius:9px 0 0 9px}.row td:last-child{border-right:1px solid #293346;border-radius:0 9px 9px 0}.source{font-size:16px;font-weight:900}.sub{color:#9da7b8;font-size:12px;margin-top:6px}.model{font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:15px;font-weight:900}.effort{color:#48a6ff;font-weight:900}.ok{color:#5ee24b;font-weight:900}.badtext{color:#ff7c8f;font-weight:900}.num{font-size:16px}.usage{font-size:16px}.small{color:#9da7b8;font-size:12px}.metric{color:#61dc51;font-weight:900}.empty{padding:40px;text-align:center;color:#aeb7c6;border:1px dashed #344054;border-radius:9px;background:#151b2a}.details td{padding:0 10px 12px}.details pre{margin:0;max-height:260px;overflow:auto;white-space:pre-wrap;word-break:break-word;background:#0c1220;border:1px solid #2a3447;border-radius:7px;padding:12px;font-size:12px;line-height:1.45}.toggle{color:#91c9ff;cursor:pointer;text-decoration:underline;text-underline-offset:3px}@media(max-width:1100px){body{padding:14px}.bar{align-items:flex-start;flex-direction:column}.table{display:block;overflow:auto}.head th,.row td{white-space:nowrap}}</style>")
	body.WriteString("</head><body><main class=\"page\">")
	body.WriteString(managementKeyForm)
	body.WriteString("<div class=\"bar\"><div class=\"title\"><h1>Venice Realtime</h1><span id=\"row-count-title\" class=\"count\">0</span></div><div class=\"actions\"><div class=\"seg\"><a href=\"accounts\">Accounts <span id=\"account-count\" class=\"count\">0</span></a><span class=\"on\">Realtime <span id=\"row-count\" class=\"count\">0</span></span></div><select id=\"page-size\" class=\"select\"><option>25</option><option selected>50</option><option>100</option><option>250</option><option>500</option></select><button id=\"prev\" class=\"btn\" type=\"button\">Prev</button><span id=\"page-info\" class=\"pageinfo\">Page 1 / 1</span><button id=\"next\" class=\"btn\" type=\"button\">Next</button><button id=\"mask\" class=\"btn\" type=\"button\">Masked</button><button id=\"failed\" class=\"btn fail off\" type=\"button\">Failed</button><button id=\"refresh\" class=\"btn\" type=\"button\">Refresh</button></div></div><div id=\"content\" class=\"empty\">Waiting for Venice requests...</div></main>")
	body.WriteString("<script>")
	body.WriteString(managementKeyScript)
	body.WriteString(`(function(){let masked=true,failed=false,openRow="",page=1,pageSize=50,aliasMap={},aliasNext=0;const content=document.getElementById("content"),rowsBadge=document.getElementById("row-count"),titleBadge=document.getElementById("row-count-title"),acctBadge=document.getElementById("account-count"),maskBtn=document.getElementById("mask"),failedBtn=document.getElementById("failed"),refreshBtn=document.getElementById("refresh"),prevBtn=document.getElementById("prev"),nextBtn=document.getElementById("next"),pageInfo=document.getElementById("page-info"),sizeSel=document.getElementById("page-size");function esc(v){return String(v==null?"":v).replace(/[&<>"']/g,c=>({"&":"&amp;","<":"&lt;",">":"&gt;","\"":"&quot;","'":"&#39;"}[c]))}function fmtMS(v){v=Number(v||0);return v>=1000?(v/1000).toFixed(v>=10000?1:2)+" s":Math.round(v)+" ms"}function usage(u){u=u||{};return {i:Number(u.input_tokens||0),o:Number(u.output_tokens||0),t:Number(u.total_tokens||0)}}function time(v){if(!v)return "";const d=new Date(v);return d.toLocaleDateString()+"<br>"+d.toLocaleTimeString()}function keyHash(row){return String(row.client_key_hash||"").toLowerCase()}function keyText(row){return aliasMap[keyHash(row)]||row.client_key||"unknown"}function keySub(row){return aliasMap[keyHash(row)]?"Alias":"API key"}function detail(row,id){return '<tr class="details" id="d-'+esc(id)+'"><td colspan="11"><pre>'+esc(JSON.stringify(row.details||[],null,2))+'</pre></td></tr>'}function rowHTML(row,i){const u=usage(row.usage),id=String(row.id||("row-"+i)),status=row.status==="Success"?'<span class="ok">Success</span>':'<span class="badtext">Failed</span>',err=row.error?'<div class="sub badtext">'+esc(row.error)+'</div>':"";return '<tr class="row"><td>'+time(row.time)+'</td><td><div class="source">'+esc(row.source)+'</div><div class="sub">Provider: venice</div>'+err+'</td><td><div class="source">'+esc(keyText(row))+'</div><div class="sub">'+esc(keySub(row))+'</div></td><td><span class="model">'+esc(row.model)+'</span></td><td><div class="effort">'+esc(row.effort||"medium")+'</div><div class="small">Tier: '+esc(row.tier||"default")+'</div></td><td>'+status+'</td><td><span class="metric">'+fmtMS(row.ttft_ms)+'</span></td><td><span class="metric">'+fmtMS(row.elapsed_ms)+'</span></td><td class="num">'+Number(row.tps||0).toFixed(0)+'</td><td><div class="usage">'+(u.t>=1000?(u.t/1000).toFixed(1)+"K":u.t)+'</div><div class="small">I '+u.i+' / O '+u.o+'</div></td><td><span class="toggle" data-id="'+esc(id)+'">Details</span></td></tr>'+(openRow===id?detail(row,id):"")}function render(data){const s=data.summary||{},total=Number(s.total||s.rows||0),pages=Number(s.pages||1)||1;page=Number(s.page||page)||1;rowsBadge.textContent=total;titleBadge.textContent=total;acctBadge.textContent=Number(s.accounts||0);pageInfo.textContent="Page "+page+" / "+pages;prevBtn.disabled=page<=1;nextBtn.disabled=page>=pages;if(!data.rows||!data.rows.length){content.className="empty";content.textContent=total?"No rows on this page.":"Waiting for Venice requests...";return}content.className="";content.innerHTML='<table class="table"><thead class="head"><tr><th>Time</th><th>Source</th><th>Key</th><th>Model</th><th>Effort</th><th>Status</th><th>TTFT</th><th>Elapsed</th><th>TPS</th><th>Usage</th><th>Detail</th></tr></thead><tbody>'+data.rows.map(rowHTML).join("")+'</tbody></table>';content.querySelectorAll(".toggle").forEach(el=>el.onclick=()=>{openRow=openRow===el.dataset.id?"":el.dataset.id;load()})}async function loadAliases(){if(Date.now()<aliasNext)return;aliasNext=Date.now()+30000;try{const res=await veniceFetch("/v0/management/api-key-aliases");if(!res.ok)return;const data=await res.json(),next={};(data.items||[]).forEach(item=>{const h=String(item.apiKeyHash||"").toLowerCase(),a=String(item.alias||"").trim();if(h&&a)next[h]=a});aliasMap=next}catch(e){}}async function load(){const url="/v0/management/plugins/venice/realtime.json?page="+page+"&page_size="+pageSize+"&masked="+(masked?1:0)+"&failed="+(failed?1:0)+"&_="+Date.now();try{await loadAliases();const res=await veniceFetch(url);if(!res.ok)throw new Error((await res.text())||("HTTP "+res.status));render(await res.json())}catch(e){content.className="empty";content.textContent=String(e&&e.message?e.message:e)}}maskBtn.onclick=()=>{masked=!masked;maskBtn.classList.toggle("off",!masked);maskBtn.textContent=masked?"Masked":"Unmasked";load()};failedBtn.onclick=()=>{failed=!failed;page=1;failedBtn.classList.toggle("off",!failed);load()};refreshBtn.onclick=()=>{aliasNext=0;load()};prevBtn.onclick=()=>{if(page>1){page--;load()}};nextBtn.onclick=()=>{page++;load()};sizeSel.onchange=()=>{pageSize=Number(sizeSel.value||50);page=1;load()};veniceOnKey=load;load();setInterval(load,1000);})();`)
	body.WriteString("</script></body></html>")
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       []byte(body.String()),
	}
}

func queryBool(values url.Values, key string) bool {
	switch strings.ToLower(strings.TrimSpace(values.Get(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func queryInt(values url.Values, key string, fallback int) int {
	raw := strings.TrimSpace(values.Get(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func htmlResponse(accounts []accountSummary) pluginapi.ManagementResponse {
	var body strings.Builder
	body.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Venice Accounts</title>")
	body.WriteString("<style>:root{color-scheme:dark}*{box-sizing:border-box}body{font-family:system-ui,-apple-system,Segoe UI,sans-serif;margin:0;padding:24px;color:#e7eaf1;background:#101723;font-size:14px}.page{max-width:1680px;margin:0 auto}.bar{display:flex;align-items:center;justify-content:space-between;gap:14px;margin-bottom:18px}.title{display:flex;align-items:center;gap:10px}h1{font-size:18px;line-height:1.2;margin:0;font-weight:800}.count{background:#0f4777;color:#9bd0ff;border-radius:999px;padding:4px 9px;font-weight:800;font-size:12px}.actions{display:flex;gap:8px;align-items:center;flex-wrap:wrap}.seg{display:flex;border-radius:9px;overflow:hidden;background:#1e2634;border:1px solid #293346}.seg a,.seg span{display:flex;align-items:center;gap:8px;padding:8px 13px;color:#9da7b8;font-weight:800;font-size:12px;text-decoration:none}.seg .on{background:#12345a;color:#58a8ff}.btn{border:1px solid #4776a8;background:#213a58;color:#dbeafe;border-radius:12px;padding:8px 13px;font-weight:800;text-decoration:none;white-space:nowrap}.grid{display:grid;grid-template-columns:repeat(4,minmax(260px,1fr));gap:16px}.card{background:#151b2a;border:1px solid #293346;border-radius:9px;padding:17px;min-height:224px;box-shadow:0 1px 0 rgba(255,255,255,.03) inset}.top{display:flex;align-items:center;gap:10px;border-bottom:1px dashed #454b59;padding-bottom:13px;margin-bottom:12px}.pill{background:#2732b5;color:#d9ddff;border-radius:999px;padding:5px 11px;font-weight:800;font-size:12px}.account{font-weight:800;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;min-width:0}.muted{color:#8d95a3;font-size:12px}.strong{color:#eef2f8;font-weight:800}.meta{display:flex;flex-wrap:wrap;gap:8px;align-items:center;margin-bottom:10px}.meter{margin-top:11px}.row{display:flex;align-items:center;justify-content:space-between;margin-bottom:5px}.label{font-weight:800}.pct{font-weight:900}.track{height:8px;background:#243b5b;border-radius:999px;overflow:hidden}.fill{height:100%;border-radius:999px;background:#5ec244}.fill.warn{background:#f0a52c}.fill.bad{background:#fb7185}.buttons{display:flex;justify-content:flex-end;gap:8px;margin-top:13px}.mini{border:1px solid #4776a8;background:#243f62;color:#e6edf8;border-radius:999px;padding:8px 14px;font-weight:800;text-decoration:none}.problem{margin-top:12px;padding:8px 10px;border:1px solid #7f3131;background:#381b21;color:#ffd5d5;border-radius:8px;font-size:12px;overflow-wrap:anywhere}details{margin-top:12px}summary{cursor:pointer;color:#9dc9ff;font-weight:800}pre{max-height:260px;overflow:auto;white-space:pre-wrap;word-break:break-word;background:#0c1220;border:1px solid #2a3447;border-radius:7px;padding:10px;font-size:12px;line-height:1.45}.empty{color:#aeb7c6}@media(max-width:1300px){.grid{grid-template-columns:repeat(3,minmax(260px,1fr))}}@media(max-width:960px){.grid{grid-template-columns:repeat(2,minmax(240px,1fr))}.bar{align-items:flex-start;flex-direction:column}}@media(max-width:620px){body{padding:14px}.grid{grid-template-columns:1fr}}</style>")
	body.WriteString("</head><body><main class=\"page\"><div class=\"bar\"><div class=\"title\"><h1>Venice Quota</h1><span class=\"count\">")
	body.WriteString(fmt.Sprint(len(accounts)))
	body.WriteString("</span></div><div class=\"actions\"><div class=\"seg\"><span class=\"on\">Accounts</span><a href=\"realtime\">Realtime</a></div><a class=\"btn\" href=\"?refresh=1\">Refresh all credentials</a></div></div>")
	if len(accounts) == 0 {
		body.WriteString("<p class=\"empty\">No Venice accounts found.</p></main></body></html>")
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       []byte(body.String()),
		}
	}
	body.WriteString("<div class=\"grid\">")
	for _, account := range accounts {
		quota, _ := json.MarshalIndent(account.Quota, "", "  ")
		creditCap := quotaMetric(account.Quota, []string{"bundledCreditsUsage", "tierCap"}, []string{"bundledCreditsUsage", "monthlyRefillCredits"})
		credits := creditAvailable(account.Quota, creditCap)
		creditReset := epochMillisText(nestedValueOrNil(account.Quota, []string{"bundledCreditsUsage", "nextRefillAt"}))
		conversation := quotaMetric(account.Quota, []string{"rateLimits", "conversation", "remaining"})
		conversationReset := epochMillisText(nestedValueOrNil(account.Quota, []string{"rateLimits", "conversation", "resetAt"}))
		image := quotaMetric(account.Quota, []string{"rateLimits", "image", "remaining"})
		imageReset := epochMillisText(nestedValueOrNil(account.Quota, []string{"rateLimits", "image", "resetAt"}))
		body.WriteString("<section class=\"card\"><div class=\"top\"><span class=\"pill\">Venice</span><div class=\"account\" title=\"")
		body.WriteString(html.EscapeString(firstNonEmpty(account.Email, account.Label, account.Name, account.ID)))
		body.WriteString("\">")
		body.WriteString(html.EscapeString(firstNonEmpty(account.Email, account.Label, account.Name, account.ID)))
		body.WriteString("</div></div><div class=\"meta\"><span class=\"muted\">Plan</span><span class=\"strong\">")
		body.WriteString(html.EscapeString(firstNonEmpty(account.AccountPlan, "-")))
		body.WriteString("</span><span class=\"muted\">| Reset credits</span><span class=\"strong\">")
		body.WriteString(html.EscapeString(resetCreditsText(account)))
		body.WriteString("</span><span class=\"muted\">| Credits</span><span class=\"strong\">")
		body.WriteString(fmt.Sprintf("%.0f", totalCredits(account.Quota, credits)))
		body.WriteString("</span></div>")
		body.WriteString(progressHTML("Monthly credits", credits, creditCap, creditReset))
		body.WriteString(progressHTML("Conversation limit", conversation, conversationLimitCap, conversationReset))
		body.WriteString(progressHTML("Image limit", image, imageLimitCap, imageReset))
		if problem := accountProblem(account); problem != "" {
			body.WriteString("<div class=\"problem\">")
			body.WriteString(html.EscapeString(problem))
			body.WriteString("</div>")
		}
		body.WriteString("<div class=\"buttons\"><a class=\"mini\" href=\"login?account=")
		body.WriteString(html.EscapeString(url.QueryEscape(firstNonEmpty(account.Name, account.ID))))
		body.WriteString("\">Re-login</a><a class=\"mini\" href=\"?refresh=1\">Refresh Quota</a></div><details><summary>Details</summary><pre>")
		body.WriteString(html.EscapeString(string(quota)))
		body.WriteString("</pre></details></section>")
	}
	body.WriteString("</div></main></body></html>")
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       []byte(body.String()),
	}
}

func nestedValue(value any, path []string) (any, bool) {
	if len(path) == 0 {
		return value, true
	}
	m, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	child, ok := m[path[0]]
	if !ok {
		return nil, false
	}
	return nestedValue(child, path[1:])
}

func nestedValueOrNil(value any, path []string) any {
	if out, ok := nestedValue(value, path); ok {
		return out
	}
	return nil
}

func quotaMetric(quota map[string]any, paths ...[]string) float64 {
	for _, path := range paths {
		if value, ok := nestedValue(quota, path); ok {
			switch typed := value.(type) {
			case float64:
				return typed
			case int:
				return float64(typed)
			case int64:
				return float64(typed)
			case json.Number:
				if parsed, err := typed.Float64(); err == nil {
					return parsed
				}
			case string:
				var parsed json.Number = json.Number(strings.TrimSpace(typed))
				if value, err := parsed.Float64(); err == nil {
					return value
				}
			}
		}
	}
	return 0
}

// totalCredits adds the credit balance that Venice's session token always
// carries (veniceCredits) to what is left of the monthly bundle.
func totalCredits(quota map[string]any, bundled float64) float64 {
	return bundled + quotaMetric(quota, []string{"veniceCredits"})
}

func creditAvailable(quota map[string]any, cap float64) float64 {
	available := quotaMetric(quota,
		[]string{"bundledCreditsUsage", "availableCredits"},
		[]string{"bundledCredits"},
	)
	if available > 0 {
		return available
	}
	used := quotaMetric(quota, []string{"bundledCreditsUsage", "usedThisCycle"})
	if cap > 0 && used > 0 {
		remaining := cap - used
		if remaining > 0 {
			return remaining
		}
	}
	return 0
}

func progressHTML(label string, value float64, cap float64, resetText string) string {
	percent := 0.0
	if cap > 0 {
		percent = value / cap * 100
	}
	if percent > 100 {
		percent = 100
	}
	class := "fill"
	if percent < 20 {
		class += " bad"
	} else if percent < 55 {
		class += " warn"
	}
	return fmt.Sprintf("<div class=\"meter\"><div class=\"row\"><span class=\"label\">%s</span><span><span class=\"pct\">%.0f%%</span> <span class=\"muted\">%s</span></span></div><div class=\"track\"><div class=\"%s\" style=\"width:%.0f%%\"></div></div></div>",
		html.EscapeString(label),
		percent,
		html.EscapeString(resetText),
		class,
		percent,
	)
}

// accountProblem is why an account cannot serve requests. The quota keeps the
// values of the last good refresh, so without this a dead session looks fine.
func accountProblem(account accountSummary) string {
	if account.Status != "error" && !account.Unavailable {
		return ""
	}
	return firstNonEmpty(account.StatusMessage, "Unavailable")
}

func resetCreditsText(account accountSummary) string {
	if value, ok := nestedValue(account.Quota, []string{"bundledCreditsUsage", "nextRefillAt"}); ok {
		return epochMillisText(value)
	}
	return "Not Recorded"
}

func shortTime(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 16 {
		return value[5:10] + ", " + value[11:16]
	}
	return value
}

func epochMillisText(value any) string {
	at, ok := epochMillis(value)
	if !ok {
		return "Not Recorded"
	}
	return at.Format("01/02, 15:04")
}

func epochMillis(value any) (time.Time, bool) {
	var millis float64
	switch typed := value.(type) {
	case float64:
		millis = typed
	case int64:
		millis = float64(typed)
	case int:
		millis = float64(typed)
	default:
		return time.Time{}, false
	}
	if millis <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(millis)).UTC(), true
}

func accountRequestText(account accountSummary) string {
	return "success " + intText(account.Success) + " / failed " + intText(account.Failed)
}

func intText(value int64) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func timeString(value interface {
	IsZero() bool
	Format(string) string
}) string {
	if value.IsZero() {
		return ""
	}
	return value.Format("2006-01-02T15:04:05Z07:00")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
