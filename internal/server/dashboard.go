package server

import (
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
	GetHeatmap() []tracker.HeatmapPoint
	GetStats(timeRange string) tracker.Stats
	GetVideoCallStats(timeRange string) tracker.VideoCallStats
	GetVideoCallHeatmap() []tracker.HeatmapPoint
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
		var data []tracker.HeatmapPoint
		if src != nil {
			data = src.GetHeatmap()
		}
		if data == nil {
			data = []tracker.HeatmapPoint{}
		}
		writeJSON(w, data)
	})

	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		timeRange := normalizeRange(r.URL.Query().Get("range"), "1h")
		var stats tracker.Stats
		if src != nil {
			stats = src.GetStats(timeRange)
		} else {
			stats = tracker.Stats{
				TopKeys:     []tracker.KeyCount{},
				History:     []tracker.TimePoint{},
				Calendar:    []tracker.TimePoint{},
				BusiestHour: -1,
				BusiestDay:  -1,
			}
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
		if vc != nil {
			writeJSON(w, vc.GetState())
		} else {
			writeJSON(w, videocall.CallState{})
		}
	})

	mux.HandleFunc("/api/videocall/stats", func(w http.ResponseWriter, r *http.Request) {
		timeRange := normalizeRange(r.URL.Query().Get("range"), "24h")
		var stats tracker.VideoCallStats
		if src != nil {
			stats = src.GetVideoCallStats(timeRange)
		} else {
			stats = tracker.VideoCallStats{
				AppBreakdown: []tracker.AppCallStats{},
				DailyMinutes: []tracker.TimePoint{},
				Heatmap:      []tracker.HeatmapPoint{},
			}
		}
		writeJSON(w, stats)
	})

	mux.HandleFunc("/api/videocall/heatmap", func(w http.ResponseWriter, r *http.Request) {
		var data []tracker.HeatmapPoint
		if src != nil {
			data = src.GetVideoCallHeatmap()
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
