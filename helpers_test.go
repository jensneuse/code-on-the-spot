package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindHelper(t *testing.T) {
	labels := parseHelpers("codex-2\nshell-1\ncodex-1\nnot~ours\n")
	assert.Equal(t, []string{"codex-1", "codex-2", "shell-1"}, labels)

	got, err := findHelper(labels, "shell", "bench")
	require.NoError(t, err)
	assert.Equal(t, "shell-1", got)
	got, err = findHelper(labels, "codex-2", "bench")
	require.NoError(t, err)
	assert.Equal(t, "codex-2", got)
	_, err = findHelper(labels, "codex", "bench")
	assert.Equal(t, "several codex run in session bench; name one: codex-1, codex-2", err.Error())
	_, err = findHelper(labels, "agy", "bench")
	assert.Equal(t, "no agy runs in session bench; spot agy bench starts one", err.Error())
}

func TestHelperTarget(t *testing.T) {
	a := &App{}
	r := repo{name: "spot"}
	assert.Equal(t, "=spot-bench", a.target(r, "bench"))
	a.helper = "codex-1"
	assert.Equal(t, "'=spot-bench~codex-1'", a.target(r, "bench"))
	assert.Equal(t, "codex", helperHarness("codex-1"))
}

func TestPaneKeys(t *testing.T) {
	assert.Equal(t, []string{"w0t12", "w0"}, paneKeys("w0t12p3:4C1A6E3B-0000-4000-8000-000000000000"))
	assert.Equal(t, []string(nil), paneKeys(""))
}

func TestItermProfile(t *testing.T) {
	parent := map[string]any{"0xf702-0x280000": map[string]any{"Action": float64(10), "Text": "b"}}
	data, err := itermProfileJSON("Default", parent, `/bin/zsh -lc "exec /bin/spot pick"`, "/bin/spot link")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(data, &got))
	bind := func(action float64) map[string]any { return map[string]any{"Action": action, "Text": itermGUID} }
	assert.Equal(t, map[string]any{"Profiles": []any{map[string]any{
		"Name":                        "spot",
		"Guid":                        itermGUID,
		"Dynamic Profile Parent Name": "Default",
		"Custom Command":              "Yes",
		"Command":                     `/bin/zsh -lc "exec /bin/spot pick"`,
		"Keyboard Map": map[string]any{
			"0xf702-0x280000": map[string]any{"Action": float64(10), "Text": "b"},
			"0x74-0x100000":   bind(27),
			"0x64-0x100000":   bind(29),
			"0x64-0x120000":   bind(28),
			"0x44-0x120000":   bind(28),
		},
		"Semantic History": map[string]any{"action": "raw command", "text": `/bin/spot link \(id) \1`},
	}}}, got)
	assert.Equal(t, "Default", itermProfileParent(data))
	// The parent's map is not changed.
	assert.Equal(t, 1, len(parent))
}

func TestParsePlist(t *testing.T) {
	v, err := parsePlist([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>0xf702-0x280000</key>
	<dict>
		<key>Action</key>
		<integer>10</integer>
		<key>Text</key>
		<string>b</string>
		<key>On</key>
		<true/>
		<key>List</key>
		<array><real>1.5</real></array>
	</dict>
	<key>empty</key>
	<dict/>
</dict>
</plist>`))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"0xf702-0x280000": map[string]any{"Action": int64(10), "Text": "b", "On": true, "List": []any{1.5}},
		"empty":           map[string]any{},
	}, v)
}
