package main

import (
	"bytes"
	"html/template"
	"strings"
	"testing"
)

func TestPanelLanguages(t *testing.T) {
	tmpl, err := template.New("panel").Funcs(template.FuncMap{"tr": panelText, "secureServiceLabel": secureServiceLabel}).Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range panelLanguages {
		state := map[string]any{"View": "settings", "Language": l.Code, "Languages": panelLanguages, "User": "<admin>", "Wake": "ac", "Allowed": true, "SecureService": "running"}
		var out bytes.Buffer
		if err := tmpl.Execute(&out, state); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), panelText(l.Code, "个性化")) || !strings.Contains(out.String(), `lang="`+l.Code+`"`) || !strings.Contains(out.String(), "&lt;admin&gt;") {
			t.Fatal(l.Code)
		}
		for key, translations := range interfaceCatalog {
			if translations[l.Code] == "" || strings.Count(translations[l.Code], "%@") != strings.Count(key, "%@") {
				t.Fatalf("%s: %s", l.Code, key)
			}
		}
	}
	if supportsLanguage("../") {
		t.Fatal("invalid language accepted")
	}
}

func TestSecureServicePanelActions(t *testing.T) {
	tmpl, err := template.New("panel").Funcs(template.FuncMap{"tr": panelText, "secureServiceLabel": secureServiceLabel}).Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	for state, actions := range map[secureServiceState]map[string]string{
		notInstalled: {"install": "安装并启用"},
		stopped:      {"start": "启动服务", "uninstall": "卸载服务"},
		running:      {"uninstall": "卸载服务"},
		outdated:     {"install": "更新服务", "uninstall": "卸载服务"},
	} {
		for _, lang := range panelLanguages {
			var out bytes.Buffer
			if err := tmpl.Execute(&out, map[string]any{"View": "settings", "Language": lang.Code, "SecureService": string(state)}); err != nil {
				t.Fatal(err)
			}
			html := out.String()
			if !strings.Contains(html, `data-state="`+string(state)+`"`) || !strings.Contains(html, panelText(lang.Code, secureServiceLabel(string(state)))) {
				t.Fatalf("%s %s: missing service status for display and refresh", lang.Code, state)
			}
			for _, op := range []string{"install", "start", "uninstall"} {
				key, want := actions[op]
				button := `name="op" value="` + op + `">`
				if strings.Contains(html, button) != want || (want && !strings.Contains(html, button+panelText(lang.Code, key))) {
					t.Fatalf("%s %s: wrong service action or label for %s", lang.Code, state, op)
				}
			}
		}
	}
}
