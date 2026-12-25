package router

import (
	"context"
	"testing"

	"github.com/xtls/xray-core/app/observatory"
	"google.golang.org/protobuf/proto"
)

type fixedObservatory struct {
	result *observatory.ObservationResult
}

func (f *fixedObservatory) Type() interface{} { return nil }
func (f *fixedObservatory) Start() error      { return nil }
func (f *fixedObservatory) Close() error      { return nil }
func (f *fixedObservatory) GetObservation(context.Context) (proto.Message, error) {
	return f.result, nil
}

func probes(try int64, delays ...int64) *observatory.ObservationResult {
	r := &observatory.ObservationResult{}
	for i, d := range delays { // 0: not probed yet, -1: failed
		if d != 0 {
			r.Status = append(r.Status, &observatory.OutboundStatus{
				OutboundTag: []string{"proxy-0", "proxy-1", "proxy-2"}[i], Alive: d > 0, Delay: max(d, 0) + max(-d, 0)*99999999, LastTryTime: try,
			})
		}
	}
	return r
}

func TestG2RayRouteChoiceKeepsTheSelectedRoute(t *testing.T) {
	steps := []struct {
		name   string
		delays []int64
		want   string
	}{
		{"nothing probed yet", []int64{0, 0, 0}, "proxy-0"},
		{"a backup answered first", []int64{0, 300, 0}, "proxy-0"},
		{"backups are a little faster", []int64{1050, 960, 990}, "proxy-0"},
		{"one slow probe", []int64{4000, 960, 990}, "proxy-0"},
		{"normal again", []int64{1100, 960, 990}, "proxy-0"},
		{"slow once more", []int64{4000, 960, 990}, "proxy-0"},
		{"and a second time in a row", []int64{4000, 960, 990}, "proxy-1"},
		{"the first backup is dead", []int64{4000, -1, 990}, "proxy-2"},
		{"the selected route recovered", []int64{1100, 960, 990}, "proxy-0"},
		{"the selected route is dead", []int64{-1, 1000, 990}, "proxy-1"},
		{"the first backup is far slower", []int64{-1, 4000, 990}, "proxy-2"},
		{"everything is dead, the fallback decides", []int64{-1, -1, -1}, ""},
		{"only the selected route works", []int64{4000, -1, -1}, "proxy-0"},
	}
	o := &fixedObservatory{}
	l := &LeastPingStrategy{ctx: context.Background(), observatory: o}
	for i, step := range steps {
		o.result = probes(int64(i+1), step.delays...)
		for connection := 0; connection < 5; connection++ { // more connections are no new evidence
			if got := l.PickOutbound([]string{"proxy-0", "proxy-1", "proxy-2"}); got != step.want {
				t.Fatalf("%s: got %q, want %q", step.name, got, step.want)
			}
		}
	}
}
