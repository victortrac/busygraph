package server

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"

	"github.com/victortrac/busygraph/internal/tracker"
	"github.com/victortrac/busygraph/internal/videocall"
)

//go:embed assets/*
var assets embed.FS

type dashboardDataSource interface {
	GetHeatmapContext(ctx context.Context, machine string) []tracker.HeatmapPoint
	GetStatsContext(ctx context.Context, timeRange, machine string, includeCalendar bool) tracker.Stats
	GetVideoCallStatsContext(ctx context.Context, timeRange, machine string) tracker.VideoCallStats
	GetVideoCallHeatmapContext(ctx context.Context, machine string) []tracker.HeatmapPoint
}

func RegisterDashboard(mux *http.ServeMux, t *tracker.Tracker, vc videocall.Detector) {
	var src dashboardDataSource
	if t != nil {
		src = t
	}
	registerDashboardRoutes(mux, assets, src, vc)
}

func registerDashboardRoutes(mux *http.ServeMux, assetFS fs.ReadFileFS, src dashboardDataSource, vc videocall.Detector) {
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/dashboard", http.StatusFound)
	})

	mux.HandleFunc("/dashboard", func(w http.ResponseWriter, r *http.Request) {
		serveEmbeddedAsset(w, assetFS, "assets/index.html", "text/html; charset=utf-8")
	})

	mux.HandleFunc("/mini", func(w http.ResponseWriter, r *http.Request) {
		serveEmbeddedAsset(w, assetFS, "assets/mini.html", "text/html; charset=utf-8")
	})

	mux.HandleFunc("/assets/charts.js", func(w http.ResponseWriter, r *http.Request) {
		serveEmbeddedAsset(w, assetFS, "assets/charts.js", "application/javascript; charset=utf-8")
	})

	mux.HandleFunc("/api/heatmap", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if ctx.Err() != nil {
			return
		}
		machine := r.URL.Query().Get("machine")
		var data []tracker.HeatmapPoint
		if src != nil {
			data = src.GetHeatmapContext(ctx, machine)
			if ctx.Err() != nil {
				return
			}
		}
		if data == nil {
			data = []tracker.HeatmapPoint{}
		}
		writeJSON(w, data)
	})

	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if ctx.Err() != nil {
			return
		}
		q := r.URL.Query()
		timeRange := normalizeRange(q.Get("range"), "1h")
		machine := q.Get("machine")
		includeCalendar := q.Get("include_calendar") != "0"
		var stats tracker.Stats
		if src != nil {
			stats = src.GetStatsContext(ctx, timeRange, machine, includeCalendar)
			if ctx.Err() != nil {
				return
			}
		} else {
			stats = tracker.Stats{
				SelectedMachine:      "all",
				HistoryBucketSeconds: statsBucketSeconds(timeRange),
				BusiestHour:          -1,
				BusiestDay:           -1,
			}
		}
		if !includeCalendar {
			stats.Calendar = []tracker.TimePoint{}
		}
		if stats.Machines == nil {
			stats.Machines = []string{}
		}
		if stats.TopKeys == nil {
			stats.TopKeys = []tracker.KeyCount{}
		}
		if stats.TopCharKeys == nil {
			stats.TopCharKeys = []tracker.KeyCount{}
		}
		if stats.TopSpecialKeys == nil {
			stats.TopSpecialKeys = []tracker.KeyCount{}
		}
		if stats.History == nil {
			stats.History = []tracker.TimePoint{}
		}
		if stats.Calendar == nil {
			stats.Calendar = []tracker.TimePoint{}
		}
		if stats.Mouse.History == nil {
			stats.Mouse.History = []tracker.TimePoint{}
		}
		if stats.Mouse.ClicksHistory == nil {
			stats.Mouse.ClicksHistory = []tracker.TimePoint{}
		}

		// Add live video call state to stats
		if vc != nil {
			vcState := vc.GetState()
			stats.VideoCall = tracker.VideoCallState{
				InCall:           vcState.InCall,
				CameraActive:     vcState.CameraActive,
				MicrophoneActive: vcState.MicrophoneActive,
				CameraUsers:      vcState.CameraUsers,
				MicrophoneUsers:  vcState.MicrophoneUsers,
			}
		}

		writeJSON(w, stats)
	})

	mux.HandleFunc("/api/videocall", func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Err() != nil {
			return
		}
		if vc != nil {
			writeJSON(w, vc.GetState())
		} else {
			writeJSON(w, videocall.CallState{})
		}
	})

	mux.HandleFunc("/api/videocall/stats", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if ctx.Err() != nil {
			return
		}
		q := r.URL.Query()
		timeRange := normalizeRange(q.Get("range"), "24h")
		machine := q.Get("machine")
		var stats tracker.VideoCallStats
		if src != nil {
			stats = src.GetVideoCallStatsContext(ctx, timeRange, machine)
			if ctx.Err() != nil {
				return
			}
		} else {
			stats = tracker.VideoCallStats{
				BucketSeconds: vcBucketSeconds(timeRange),
			}
		}
		if stats.AppBreakdown == nil {
			stats.AppBreakdown = []tracker.AppCallStats{}
		}
		if stats.DailyMinutes == nil {
			stats.DailyMinutes = []tracker.TimePoint{}
		}
		if stats.BucketMinutes == nil {
			stats.BucketMinutes = []tracker.TimePoint{}
		}
		if stats.Heatmap == nil {
			stats.Heatmap = []tracker.HeatmapPoint{}
		}
		writeJSON(w, stats)
	})

	mux.HandleFunc("/api/videocall/heatmap", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if ctx.Err() != nil {
			return
		}
		machine := r.URL.Query().Get("machine")
		var data []tracker.HeatmapPoint
		if src != nil {
			data = src.GetVideoCallHeatmapContext(ctx, machine)
			if ctx.Err() != nil {
				return
			}
		}
		if data == nil {
			data = []tracker.HeatmapPoint{}
		}
		writeJSON(w, data)
	})
}

func serveEmbeddedAsset(w http.ResponseWriter, assetFS fs.ReadFileFS, assetPath, contentType string) {
	content, err := assetFS.ReadFile(assetPath)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(content)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func normalizeRange(raw, fallback string) string {
	switch raw {
	case "1h", "24h", "7d", "30d", "1y":
		return raw
	default:
		return fallback
	}
}

func statsBucketSeconds(timeRange string) int {
	switch timeRange {
	case "7d", "30d":
		return 3600
	case "1y":
		return 86400
	default:
		return 60
	}
}

func vcBucketSeconds(timeRange string) int {
	switch timeRange {
	case "1h":
		return 60
	case "7d", "30d", "1y":
		return 86400
	default:
		return 3600
	}
}
