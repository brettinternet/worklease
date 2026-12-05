package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"

	"github.com/brettinternet/worklease/internal/instructions"
	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/resource"
)

func contains(a []string, v string) bool {
	for _, x := range a {
		if x == v {
			return true
		}
	}
	return false
}
func argString(a map[string]any, k string) (string, error) {
	if v, ok := a[k]; ok {
		if x, ok := v.(string); ok {
			return x, nil
		}
		return "", reason.Invalid(k + " must be a string")
	}
	return "", nil
}
func argBool(a map[string]any, k string, d bool) (bool, error) {
	if v, ok := a[k]; ok {
		if x, ok := v.(bool); ok {
			return x, nil
		}
		return false, reason.Invalid(k + " must be a boolean")
	}
	return d, nil
}
func argNumber(a map[string]any, k string, d float64) (float64, error) {
	if v, ok := a[k]; ok {
		switch x := v.(type) {
		case json.Number:
			f, e := x.Float64()
			return f, e
		case float64:
			return x, nil
		default:
			return 0, reason.Invalid(k + " must be a number")
		}
	}
	return d, nil
}
func opID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic("secure random unavailable")
	}
	return hex.EncodeToString(b[:])
}

func validateArgs(name string, a map[string]any) error {
	allowed := map[string]map[string]bool{
		"key":     {"provider": true, "source": true, "item": true, "path": true, "coordinationOnly": true},
		"acquire": {"lease": true, "resources": true, "provider": true, "source": true, "item": true, "path": true, "ttl": true, "wait": true, "workKey": true, "agentId": true, "sessionId": true, "coordinationOnly": true, "autoHeartbeat": true, "maxHold": true},
		"status":  {"lease": true, "resources": true}, "list": {"resource": true},
		"heartbeat": {"lease": true, "ttl": true}, "checkpoint": {"lease": true, "data": true, "ttl": true}, "verify": {"lease": true, "resources": true},
		"watch": {"cursor": true, "resources": true, "until": true, "timeout": true}, "events": {"cursor": true, "limit": true}, "release": {"lease": true, "reason": true}, "instructions": {"topic": true},
	}
	if allowed[name] == nil {
		return reason.Invalid("unknown tool")
	}
	for k := range a {
		if !allowed[name][k] {
			return reason.Invalid("unknown argument: " + k)
		}
	}
	strings := []string{"provider", "source", "item", "path", "lease", "cursor", "until", "workKey", "agentId", "sessionId", "reason", "topic", "resource", "view"}
	for _, k := range strings {
		if _, ok := a[k]; ok {
			if _, ok := a[k].(string); !ok {
				return reason.Invalid(k + " must be a string")
			}
		}
	}
	for _, k := range []string{"coordinationOnly", "autoHeartbeat", "claim", "start", "allProjects"} {
		if _, ok := a[k]; ok {
			if _, ok := a[k].(bool); !ok {
				return reason.Invalid(k + " must be a boolean")
			}
		}
	}
	for _, k := range []string{"ttl", "wait", "timeout", "maxHold", "limit"} {
		if v, ok := a[k]; ok {
			if !validNumber(v, k == "limit") {
				return reason.Invalid(k + " must be a number")
			}
		}
	}
	for _, k := range []string{"resources"} {
		if v, ok := a[k]; ok {
			if _, err := stringList(v); err != nil {
				return err
			}
		}
	}
	if v, ok := a["data"]; ok {
		if _, ok := v.(map[string]any); !ok {
			return reason.Invalid("data must be an object")
		}
	}
	if name == "heartbeat" || name == "checkpoint" || name == "verify" || name == "release" {
		if _, ok := a["lease"].(string); !ok || a["lease"] == "" {
			return reason.Invalid("lease is required")
		}
	}
	if name == "instructions" {
		topic, _ := a["topic"].(string)
		if _, err := instructions.For(topic); err != nil {
			return reason.Invalid(err.Error())
		}
	}
	if name == "status" {
		_, leaseOK := a["lease"]
		_, resourcesOK := a["resources"]
		if leaseOK == resourcesOK {
			return reason.Invalid("status requires exactly one of lease or resources")
		}
	}
	if name == "key" {
		if err := exclusiveResourceMode(a, false); err != nil {
			return err
		}
	}
	if name == "acquire" {
		if ref, hasLease := a["lease"]; hasLease && ref != "" {
			if len(a) != 1 {
				return reason.New(reason.ReasonResourceInputConflict, "pending acquire replay accepts only the lease reference")
			}
		} else if err := exclusiveResourceMode(a, true); err != nil {
			return err
		}
	}
	if name == "watch" {
		_, cursorOK := a["cursor"]
		_, resourcesOK := a["resources"]
		_, untilOK := a["until"]
		if cursorOK == (resourcesOK || untilOK) || (!cursorOK && (!resourcesOK || !untilOK)) {
			return reason.Invalid("watch requires cursor or resources and until")
		}
	}
	if name == "events" {
		if v, ok := a["limit"]; ok && !validNumber(v, true) {
			return reason.Invalid("limit must be an integer")
		}
	}
	return nil
}

func validNumber(v any, integer bool) bool {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return false
		}
		n = f
	default:
		return false
	}
	return !math.IsNaN(n) && !math.IsInf(n, 0) && (!integer || math.Trunc(n) == n)
}

func exclusiveResourceMode(a map[string]any, acquire bool) error {
	_, direct := a["resources"]
	_, path := a["path"]
	_, p := a["provider"]
	_, src := a["source"]
	_, item := a["item"]
	triple := p || src || item
	modes := 0
	if direct {
		modes++
	}
	if path {
		modes++
	}
	if triple {
		modes++
	}
	if modes != 1 {
		return reason.Invalid("resource input modes are exclusive")
	}
	if path && triple {
		return reason.New(reason.ReasonResourceInputConflict, "resource input modes are exclusive")
	}
	if triple && (!p || !src || !item) {
		return reason.Invalid("provider input requires provider, source, and item")
	}
	_ = acquire
	return nil
}
func resourceInputs(a map[string]any) ([]string, error) {
	coordination, _ := a["coordinationOnly"].(bool)
	if v, ok := a["resources"]; ok {
		var arr []any
		switch x := v.(type) {
		case []any:
			arr = x
		case []string:
			for _, item := range x {
				arr = append(arr, item)
			}
		default:
		}
		if len(arr) == 0 || len(arr) > 32 {
			return nil, reason.Invalid("resources must contain 1 to 32 strings")
		}
		out := make([]string, len(arr))
		for i, x := range arr {
			var ok bool
			out[i], ok = x.(string)
			if !ok {
				return nil, reason.Invalid("resources must contain strings")
			}
			if _, e := resource.Direct(out[i], coordination); e != nil {
				return nil, e
			}
		}
		return out, nil
	}
	path, _ := a["path"].(string)
	p, _ := a["provider"].(string)
	src, _ := a["source"].(string)
	item, _ := a["item"].(string)
	if path != "" && (p != "" || src != "" || item != "") {
		return nil, reason.New(reason.ReasonResourceInputConflict, "resource input modes are exclusive")
	}
	if path == "" && (p == "" || src == "" || item == "") {
		return nil, reason.Invalid("resource input is required")
	}
	co, _ := a["coordinationOnly"].(bool)
	k, e := resource.Resolve(resource.Input{Provider: p, Source: src, Item: item, Path: path, CoordinationOnly: co})
	if e != nil {
		return nil, e
	}
	return []string{k.Resource}, nil
}
func (s *Server) key(a map[string]any) (any, error) {
	co, e := argBool(a, "coordinationOnly", false)
	if e != nil {
		return nil, e
	}
	var k resource.Key
	if raw, ok := a["path"]; ok {
		path, _ := raw.(string)
		k, e = resource.Resolve(resource.Input{Path: path, CoordinationOnly: co})
	} else if _, ok := a["resources"]; ok {
		return nil, reason.Invalid("resources are not valid for key")
	} else {
		k, e = resource.Resolve(resource.Input{Provider: valueString(a, "provider"), Source: valueString(a, "source"), Item: valueString(a, "item"), CoordinationOnly: co})
	}
	if e != nil {
		return nil, e
	}
	return map[string]any{"provider": k.Provider, "source": k.Source, "item": k.Item, "resource": k.Resource, "capability": k.Capability, "scope": k.Scope, "identityScope": k.IdentityScope, "localReplaceAllowed": k.LocalReplaceAllowed, "providerFencing": k.ProviderFencing, "genericExecutionGuarantee": "local-coordination"}, nil
}
func valueString(a map[string]any, key string) string { v, _ := a[key].(string); return v }
