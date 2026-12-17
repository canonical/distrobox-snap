package snapmeta

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type appMeta struct {
	fields  map[string]string
	plugs   []string
	sockets map[string]map[string]string
}

func leadingSpaces(line string) int {
	n := 0
	for n < len(line) && line[n] == ' ' {
		n++
	}
	return n
}

func parseSnapcraft(t *testing.T, content string) (map[string]*appMeta, map[string]map[string]string) {
	t.Helper()
	apps := make(map[string]*appMeta)
	topPlugs := make(map[string]map[string]string)
	var (
		section       string
		currentApp    *appMeta
		currentSocket string
		currentPlug   string
		listKind      string
	)
	for lineNo, raw := range strings.Split(content, "\n") {
		if strings.ContainsRune(raw, '\t') {
			t.Fatalf("line %d contains tab indentation", lineNo+1)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := leadingSpaces(raw)
		if indent == 0 {
			currentApp = nil
			currentSocket = ""
			currentPlug = ""
			listKind = ""
			section = strings.TrimSuffix(trimmed, ":")
			continue
		}
		switch section {
		case "apps":
			if indent == 2 && strings.HasSuffix(trimmed, ":") {
				name := strings.TrimSuffix(trimmed, ":")
				currentApp = &appMeta{
					fields:  make(map[string]string),
					sockets: make(map[string]map[string]string),
				}
				apps[name] = currentApp
				currentSocket = ""
				listKind = ""
				continue
			}
			if currentApp == nil {
				continue
			}
			if indent == 4 {
				currentSocket = ""
				key, value, hasValue := strings.Cut(trimmed, ":")
				if !hasValue {
					t.Fatalf("line %d malformed app entry %q", lineNo+1, trimmed)
				}
				value = strings.TrimSpace(value)
				switch {
				case key == "plugs" && value == "":
					listKind = "plugs"
				case key == "sockets" && value == "":
					listKind = "sockets"
				default:
					listKind = ""
					if value != "" {
						currentApp.fields[key] = value
					}
				}
				continue
			}
			if listKind == "plugs" && indent == 6 && strings.HasPrefix(trimmed, "- ") {
				currentApp.plugs = append(currentApp.plugs, strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")))
				continue
			}
			if listKind == "sockets" && indent == 6 && strings.HasSuffix(trimmed, ":") {
				currentSocket = strings.TrimSuffix(trimmed, ":")
				currentApp.sockets[currentSocket] = make(map[string]string)
				continue
			}
			if listKind == "sockets" && currentSocket != "" && indent == 8 {
				key, value, ok := strings.Cut(trimmed, ":")
				if !ok {
					t.Fatalf("line %d malformed socket entry %q", lineNo+1, trimmed)
				}
				currentApp.sockets[currentSocket][key] = strings.TrimSpace(value)
			}
		case "plugs":
			if indent == 2 && strings.HasSuffix(trimmed, ":") {
				currentPlug = strings.TrimSuffix(trimmed, ":")
				topPlugs[currentPlug] = make(map[string]string)
				continue
			}
			if currentPlug != "" && indent == 4 {
				key, value, ok := strings.Cut(trimmed, ":")
				if !ok {
					t.Fatalf("line %d malformed plug entry %q", lineNo+1, trimmed)
				}
				topPlugs[currentPlug][key] = strings.TrimSpace(value)
			}
		}
	}
	return apps, topPlugs
}

func hasPlug(app *appMeta, name string) bool {
	for _, plug := range app.plugs {
		if plug == name {
			return true
		}
	}
	return false
}

func TestSnapcraftMetadata(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	data, err := os.ReadFile(filepath.Join(root, "snap", "snapcraft.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	apps, topPlugs := parseSnapcraft(t, content)

	for _, name := range []string{"distrobox", "toolboxd"} {
		app, ok := apps[name]
		if !ok {
			t.Fatalf("app %q missing", name)
		}
		for _, plug := range []string{
			"home", "network", "network-bind", "rootless-container",
			"opengl", "wayland", "x11", "audio-playback",
		} {
			if !hasPlug(app, plug) {
				t.Fatalf("%s app missing plug %q (plugs=%v)", name, plug, app.plugs)
			}
		}
		for _, absent := range []string{"audio-record", "ubuntu-toolbox-seed"} {
			if hasPlug(app, absent) {
				t.Fatalf("%s app unexpectedly has plug %q", name, absent)
			}
		}
	}

	seed, ok := apps["seed-import"]
	if !ok {
		t.Fatal("seed-import app missing")
	}
	wantFields := map[string]string{
		"command":           "bin/seed-import",
		"daemon":            "simple",
		"daemon-scope":      "user",
		"restart-condition": "never",
	}
	for key, want := range wantFields {
		if got := seed.fields[key]; got != want {
			t.Fatalf("seed-import %s = %q, want %q", key, got, want)
		}
	}
	if !reflect.DeepEqual(seed.plugs, []string{"network-bind", "rootless-container", "ubuntu-toolbox-seed"}) {
		t.Fatalf("seed-import plugs = %v", seed.plugs)
	}
	socket := seed.sockets["seed-import-socket"]
	if socket == nil {
		t.Fatalf("seed-import socket missing (sockets=%v)", seed.sockets)
	}
	if got, want := socket["listen-stream"], "$XDG_RUNTIME_DIR/seed-import.sock"; got != want {
		t.Fatalf("socket listen-stream = %q, want %q", got, want)
	}
	if got, want := socket["socket-mode"], "0600"; got != want {
		t.Fatalf("socket-mode = %q, want %q", got, want)
	}

	shell, ok := apps["toolbox-shell"]
	if !ok {
		t.Fatal("toolbox-shell app missing")
	}
	if len(shell.plugs) != 0 {
		t.Fatalf("toolbox-shell unexpectedly has plugs: %v", shell.plugs)
	}
	if strings.Contains(content, "- audio-record") {
		t.Fatal("snapcraft.yaml must not declare/connect audio-record")
	}
	if !strings.Contains(content, "- xdg-dbus-proxy") {
		t.Fatal("snapcraft.yaml must stage xdg-dbus-proxy for the isolated D-Bus proxy")
	}

	plug := topPlugs["ubuntu-toolbox-seed"]
	if plug == nil {
		t.Fatalf("top-level ubuntu-toolbox-seed content plug missing (plugs=%v)", topPlugs)
	}
	if plug["interface"] != "content" || plug["content"] != "ubuntu-toolbox-seed" || plug["target"] != "$SNAP/seed" {
		t.Fatalf("ubuntu-toolbox-seed plug = %v", plug)
	}
	for _, want := range []string{
		"build seed-import seed-import",
		`install -Dm755 "${CRAFT_PART_BUILD}/seed-import" "${CRAFT_PART_INSTALL}/bin/seed-import"`,
		`ln -sf crun-wrapper "${CRAFT_PART_INSTALL}/bin/crun-wrapper-seed-import"`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("snapcraft.yaml missing build/install snippet %q", want)
		}
	}
}
