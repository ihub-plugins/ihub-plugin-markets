package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	kit "ihub-plugin-markets/kit"
)

//go:embed locales/zh-CN.json
var zhRaw []byte

//go:embed locales/en.json
var enRaw []byte

var catZH map[string]string
var catEN map[string]string

func init() {
	_ = json.Unmarshal(zhRaw, &catZH)
	_ = json.Unmarshal(enRaw, &catEN)
}

func tr(locale, key string, vars map[string]any) string {
	s := ""
	if kit.IsZh(locale) {
		s = catZH[key]
	}
	if s == "" {
		s = catEN[key]
	}
	if s == "" {
		s = key
	}
	for k, v := range vars {
		s = strings.ReplaceAll(s, "{"+k+"}", fmt.Sprint(v))
	}
	return s
}

func clip80(s string) string {
	r := []rune(s)
	if len(r) <= 80 {
		return s
	}
	return string(r[:79]) + "…"
}
