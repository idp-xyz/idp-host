package main

import (
	"fmt"
	"reflect"
	"testing"

	"idp-host/internal/config"
)

// D347: every list of tool names a gateway's configuration has reaches the harness: one that is read and not handed on is a control that is silently off.
func TestEveryToolListOfAGatewayReachesTheHarness(t *testing.T) {
	g := config.Gateway{Name: "edge", ParallelCalls: 3, Deliveries: []config.Delivery{{Stage: []string{"s__stage"}, Commit: "s__commit", Discard: "s__discard"}}}
	in := reflect.ValueOf(&g).Elem()
	lists := 0
	for i := range in.NumField() {
		if in.Field(i).Type() == reflect.TypeFor[[]string]() {
			in.Field(i).Set(reflect.ValueOf([]string{in.Type().Field(i).Name}))
			lists++
		}
	}
	if lists < 8 {
		t.Fatalf("%d lists", lists)
	}
	out := gatewayRules(g)
	for i := range in.NumField() {
		if in.Field(i).Type() != reflect.TypeFor[[]string]() {
			continue
		}
		name := in.Type().Field(i).Name
		f := reflect.ValueOf(out).Elem().FieldByName(name)
		if !f.IsValid() || fmt.Sprint(f.Interface()) != "["+name+"]" {
			t.Errorf("%s is not handed on", name)
		}
	}
	if out.Name != "edge" || out.ParallelCalls != 3 || len(out.Deliveries) != 1 || out.Deliveries[0].Commit != "s__commit" {
		t.Errorf("%+v", out)
	}
	if got := publicResultTools([]config.Gateway{g, {Name: "bare"}}); fmt.Sprint(got) != "map[edge:[PublicResultTools]]" {
		t.Errorf("%v", got)
	}
}
