//go:build windows

package platform

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"
)

// ReadRegistry safely reads values and subkeys from a Windows Registry key (read-only).
func (b *windowsBackend) ReadRegistry(_ context.Context, hive, subKey, valueName string) (*RegistryReadResult, error) {
	root, canonicalHive, err := parseRegistryHive(hive)
	if err != nil {
		return nil, err
	}
	cleanSub := strings.Trim(strings.ReplaceAll(strings.TrimSpace(subKey), "/", `\`), `\`)
	if cleanSub == "" {
		return nil, errors.New("sub_key is required")
	}

	k, err := registry.OpenKey(root, cleanSub, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, fmt.Errorf("open registry %s\\%s: %w", canonicalHive, cleanSub, err)
	}
	defer k.Close()

	res := &RegistryReadResult{
		Hive:   canonicalHive,
		SubKey: cleanSub,
		Values: make(map[string]any),
	}

	if vn := strings.TrimSpace(valueName); vn != "" {
		val, err := readRegValueAny(k, vn)
		if err != nil {
			return nil, fmt.Errorf("read value %q: %w", vn, err)
		}
		res.Values[vn] = val
		return res, nil
	}

	names, err := k.ReadValueNames(200)
	if err == nil {
		sort.Strings(names)
		for _, n := range names {
			if val, vErr := readRegValueAny(k, n); vErr == nil {
				keyLabel := n
				if keyLabel == "" {
					keyLabel = "(Default)"
				}
				res.Values[keyLabel] = val
			}
		}
	}
	subKeys, err := k.ReadSubKeyNames(200)
	if err == nil {
		sort.Strings(subKeys)
		res.SubKeys = subKeys
	}
	return res, nil
}

func parseRegistryHive(raw string) (registry.Key, string, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "HKCU", "HKEY_CURRENT_USER":
		return registry.CURRENT_USER, "HKCU", nil
	case "HKLM", "HKEY_LOCAL_MACHINE":
		return registry.LOCAL_MACHINE, "HKLM", nil
	case "HKCR", "HKEY_CLASSES_ROOT":
		return registry.CLASSES_ROOT, "HKCR", nil
	case "HKU", "HKEY_USERS":
		return registry.USERS, "HKU", nil
	case "HKCC", "HKEY_CURRENT_CONFIG":
		return registry.CURRENT_CONFIG, "HKCC", nil
	default:
		return 0, "", fmt.Errorf("unsupported registry hive %q (use HKCU, HKLM, HKCR, HKU, or HKCC)", raw)
	}
}

func readRegValueAny(k registry.Key, name string) (any, error) {
	_, valType, err := k.GetValue(name, nil)
	if err != nil {
		return nil, err
	}
	switch valType {
	case registry.SZ, registry.EXPAND_SZ:
		s, _, err := k.GetStringValue(name)
		return s, err
	case registry.MULTI_SZ:
		ss, _, err := k.GetStringsValue(name)
		return ss, err
	case registry.DWORD, registry.QWORD:
		v, _, err := k.GetIntegerValue(name)
		return v, err
	case registry.BINARY:
		b, _, err := k.GetBinaryValue(name)
		if err != nil {
			return nil, err
		}
		if len(b) > 128 {
			return hex.EncodeToString(b[:128]) + fmt.Sprintf("...(%d bytes)", len(b)), nil
		}
		return hex.EncodeToString(b), nil
	default:
		return fmt.Sprintf("<type %d>", valType), nil
	}
}

var installedAppsCache = struct {
	mu      sync.Mutex
	apps    []InstalledApp
	hasUWP  bool
	at      time.Time
}{}

// ListInstalledApps discovers installed desktop shortcuts, Uninstall registry apps, and
// Microsoft Store (UWP) apps with exact launch targets (e.g. shell:AppsFolder\...).
func (b *windowsBackend) ListInstalledApps(ctx context.Context, filter string, limit int) ([]InstalledApp, error) {
	if limit <= 0 {
		limit = 80
	}
	if limit > 300 {
		limit = 300
	}

	const appCacheTTL = 5 * time.Minute
	installedAppsCache.mu.Lock()
	var all []InstalledApp
	if len(installedAppsCache.apps) > 0 && installedAppsCache.hasUWP && time.Since(installedAppsCache.at) < appCacheTTL {
		all = installedAppsCache.apps
	} else {
		// Hold lock during collection so concurrent Warmup() and caller share one collection instead of racing.
		collected, hasUWP := collectInstalledApps(ctx)
		if len(collected) > 0 {
			installedAppsCache.apps = collected
			installedAppsCache.hasUWP = hasUWP
			installedAppsCache.at = time.Now()
		}
		all = installedAppsCache.apps
	}
	installedAppsCache.mu.Unlock()

	filterLow := strings.ToLower(strings.TrimSpace(filter))
	out := make([]InstalledApp, 0, min(len(all), limit))
	for _, app := range all {
		if filterLow != "" &&
			!strings.Contains(strings.ToLower(app.Name), filterLow) &&
			!strings.Contains(strings.ToLower(app.LaunchTarget), filterLow) &&
			!strings.Contains(strings.ToLower(app.Publisher), filterLow) {
			continue
		}
		out = append(out, app)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func collectInstalledApps(ctx context.Context) ([]InstalledApp, bool) {
	seen := make(map[string]InstalledApp, 128)
	hasUWP := false
	add := func(app InstalledApp) {
		key := strings.ToLower(strings.TrimSpace(app.Name))
		if key == "" || app.LaunchTarget == "" {
			return
		}
		if _, exists := seen[key]; !exists {
			seen[key] = app
		}
	}

	// 1. Get-StartApps covers BOTH classic Start Menu desktop apps and Microsoft Store (UWP) apps
	//    with exact AppIDs launchable via shell:AppsFolder\<AppID>.
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const psStartApps = `Get-StartApps | ForEach-Object { [PSCustomObject]@{ name = $_.Name; id = $_.AppID } } | ConvertTo-Json -Compress`
	cmd := newHiddenPowerShellCommand(cmdCtx, psStartApps)
	if raw, err := cmd.Output(); err == nil {
		trimmed := strings.TrimSpace(string(raw))
		if strings.HasPrefix(trimmed, "{") {
			trimmed = "[" + trimmed + "]"
		}
		var rows []struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		}
		if json.Unmarshal([]byte(trimmed), &rows) == nil && len(rows) > 0 {
			hasUWP = true
			for _, r := range rows {
				if strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.ID) == "" {
					continue
				}
				src := "uwp"
				target := `shell:AppsFolder\` + r.ID
				if strings.Contains(r.ID, `\`) && strings.HasSuffix(strings.ToLower(r.ID), ".exe") {
					src = "start_menu"
				}
				add(InstalledApp{
					Name:         strings.TrimSpace(r.Name),
					LaunchTarget: target,
					Source:       src,
				})
			}
		}
	}

	// 2. Scan Start Menu .lnk shortcuts directly (instant, works even if PowerShell is slow).
	for _, base := range []string{
		filepath.Join(os.Getenv("ProgramData"), "Microsoft", "Windows", "Start Menu", "Programs"),
		filepath.Join(os.Getenv("APPDATA"), "Microsoft", "Windows", "Start Menu", "Programs"),
	} {
		if base == "" {
			continue
		}
		_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.EqualFold(filepath.Ext(d.Name()), ".lnk") {
				name := strings.TrimSuffix(d.Name(), filepath.Ext(d.Name()))
				if strings.Contains(strings.ToLower(name), "uninstall") {
					return nil
				}
				add(InstalledApp{
					Name:         name,
					LaunchTarget: path,
					Source:       "start_menu",
				})
			}
			return nil
		})
	}

	// 3. Enrich with Uninstall registry metadata (publisher & version).
	regPaths := []struct {
		root registry.Key
		path string
	}{
		{registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
		{registry.LOCAL_MACHINE, `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`},
		{registry.CURRENT_USER, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
	}
	for _, rp := range regPaths {
		k, err := registry.OpenKey(rp.root, rp.path, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		subs, _ := k.ReadSubKeyNames(400)
		for _, sub := range subs {
			sk, err := registry.OpenKey(k, sub, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			dispName, _, _ := sk.GetStringValue("DisplayName")
			pub, _, _ := sk.GetStringValue("Publisher")
			ver, _, _ := sk.GetStringValue("DisplayVersion")
			dispIcon, _, _ := sk.GetStringValue("DisplayIcon")
			sk.Close()
			if strings.TrimSpace(dispName) == "" {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(dispName))
			if existing, ok := seen[key]; ok {
				if existing.Publisher == "" {
					existing.Publisher = strings.TrimSpace(pub)
				}
				if existing.Version == "" {
					existing.Version = strings.TrimSpace(ver)
				}
				seen[key] = existing
			} else if exe := extractExeFromDisplayIcon(dispIcon); exe != "" {
				seen[key] = InstalledApp{
					Name:         strings.TrimSpace(dispName),
					LaunchTarget: exe,
					Source:       "registry",
					Publisher:    strings.TrimSpace(pub),
					Version:      strings.TrimSpace(ver),
				}
			}
		}
		k.Close()
	}

	out := make([]InstalledApp, 0, len(seen))
	for _, a := range seen {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, hasUWP
}

func extractExeFromDisplayIcon(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.LastIndex(s, ","); idx > 0 {
		s = s[:idx]
	}
	s = strings.Trim(s, `" `)
	if strings.HasSuffix(strings.ToLower(s), ".exe") {
		if info, err := os.Stat(s); err == nil && !info.IsDir() {
			return s
		}
	}
	return ""
}

const winSearchIndexScript = `
$ErrorActionPreference = 'Stop'
$q = [string]$env:PC_SEARCH_QUERY
$scope = [string]$env:PC_SEARCH_SCOPE
$lim = [int]$env:PC_SEARCH_LIMIT
if ($lim -le 0) { $lim = 50 }
$escQ = $q.Replace("'", "''")
$sql = "SELECT TOP $lim System.ItemPathDisplay, System.FileName, System.Size, System.DateModified FROM SYSTEMINDEX WHERE System.FileName LIKE '%$escQ%'"
if (-not [string]::IsNullOrWhiteSpace($scope)) {
  $scopeUri = "file:" + ($scope.Replace('\', '/').TrimEnd('/'))
  $escScope = $scopeUri.Replace("'", "''")
  $sql += " AND SCOPE='$escScope'"
}
$sql += " ORDER BY System.DateModified DESC"

$conn = New-Object -ComObject ADODB.Connection
$rs = New-Object -ComObject ADODB.Recordset
try {
  $conn.Open("Provider=Search.CollatorDSO;Extended Properties='Application=Windows';")
  $rs.Open($sql, $conn)
  $items = @()
  while (-not $rs.EOF) {
    $p = [string]$rs.Fields.Item("System.ItemPathDisplay").Value
    $n = [string]$rs.Fields.Item("System.FileName").Value
    $sz = 0
    try { $sz = [int64]$rs.Fields.Item("System.Size").Value } catch {}
    $mod = ""
    try {
      $dt = $rs.Fields.Item("System.DateModified").Value
      if ($null -ne $dt) { $mod = ([datetime]$dt).ToUniversalTime().ToString("o") }
    } catch {}
    if (-not [string]::IsNullOrWhiteSpace($p)) {
      $items += [PSCustomObject]@{ path = $p; name = $n; size = $sz; modified = $mod }
    }
    $rs.MoveNext()
  }
  if ($items.Count -eq 0) { Write-Output "[]" }
  else { $items | ConvertTo-Json -Compress }
} finally {
  try { $rs.Close() } catch {}
  try { $conn.Close() } catch {}
}
`

// FastFileSearch queries Windows Search Index (Search.CollatorDSO) for sub-second whole-PC
// file lookup by filename substring, with optional directory scope.
func (b *windowsBackend) FastFileSearch(ctx context.Context, query, scope string, limit int) ([]FastFileMatch, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, errors.New("query is required")
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := newHiddenPowerShellCommand(cmdCtx, winSearchIndexScript)
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PC_SEARCH_QUERY") || strings.EqualFold(k, "PC_SEARCH_SCOPE") || strings.EqualFold(k, "PC_SEARCH_LIMIT") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PC_SEARCH_QUERY="+q,
		"PC_SEARCH_SCOPE="+strings.TrimSpace(scope),
		fmt.Sprintf("PC_SEARCH_LIMIT=%d", limit),
	)
	cmd.Env = env

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("Windows Search Index query failed: %w", err)
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" || trimmed == "[]" {
		return []FastFileMatch{}, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		trimmed = "[" + trimmed + "]"
	}
	var matches []FastFileMatch
	if err := json.Unmarshal([]byte(trimmed), &matches); err != nil {
		return nil, fmt.Errorf("parse Windows Search Index results: %w", err)
	}
	return matches, nil
}
