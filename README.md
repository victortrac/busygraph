# BusyGraph

BusyGraph is a background application for macOS and Linux that tracks your keystrokes, mouse activity (distance, clicks, scrolls), and video call time, aggregating them by minute. It exports aggregate metrics via a built-in Prometheus exporter and provides a local offline-capable dashboard for visualization.

![BusyGraph Dashboard](screenshot.png)

## Features

-   **Keystroke Tracking**: Counts keystrokes per minute locally and computes typing insights.
-   **Mouse Tracking**: Tracks mouse and touchpad distance (pixels/meters), clicks (left/right), and scroll usage.
-   **Video Call Detection**: Tracks active video calls along with camera and microphone usage.
-   **Privacy-Focused**: Data is stored locally in a SQLite database, the HTTP server binds to loopback (`127.0.0.1:2112`) by default with DNS-rebinding protection, and the dashboard runs completely offline with zero external CDN requests.
-   **Dashboard & Quick Stats**: Built-in web dashboard (`1h`, `24h`, `7d`, `30d`, `1y`) plus a lightweight Quick Stats popup window (`--mini`).
-   **Prometheus Metrics**: Exposes aggregate Prometheus metrics at `/metrics` for integration with your own monitoring stack (Prometheus, Grafana, etc.).
-   **System Tray**: Runs quietly in the background with a system tray icon showing rolling 24-hour stats and quick controls.

## Installation

### Prerequisites

-   **Go**: 1.25 or later.
-   **Linux (Ubuntu 24.04+ / Debian Trixie+)**:
    ```bash
    sudo apt-get update
    sudo apt-get install libwebkit2gtk-4.1-dev libgtk-3-dev libayatana-appindicator3-dev
    # webview_go expects webkit2gtk-4.0 pkg-config; create a symlink for the compatible 4.1 package
    pcdir="$(pkg-config --variable=pcfiledir webkit2gtk-4.1)"
    sudo ln -sf "${pcdir}/webkit2gtk-4.1.pc" "${pcdir}/webkit2gtk-4.0.pc"
    ```
    *(On older Ubuntu 22.04 / Debian 12 systems where `libwebkit2gtk-4.0-dev` is available, you can install `libwebkit2gtk-4.0-dev libgtk-3-dev libayatana-appindicator3-dev` directly without creating the symlink.)*
-   **Linux (Arch)**:
    ```bash
    sudo pacman -S webkit2gtk-4.1 libayatana-appindicator gtk3
    # webview_go expects webkit2gtk-4.0 pkg-config; create a symlink for the compatible 4.1 package
    sudo ln -sf /usr/lib/pkgconfig/webkit2gtk-4.1.pc /usr/lib/pkgconfig/webkit2gtk-4.0.pc
    ```

### Building from Source

```bash
git clone https://github.com/victortrac/busygraph.git
cd busygraph
go build -o busygraph .
```

## Usage

Run the application:

```bash
./busygraph
```

Or run directly with Go:

```bash
go run .
```

### Command-Line Flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-addr` | `127.0.0.1:2112` | HTTP listen address for the dashboard and `/metrics` server (e.g. `-addr 127.0.0.1:9090` or `-addr 0.0.0.0:2112` to expose on LAN). |
| `--mini` | `false` | Open the standalone Quick Stats popup window (exits cleanly if already open). |

On **macOS**, you will be prompted to grant "Accessibility" permissions on the first run. This is required to listen to global input events.

On **Linux**, your user must be in the `input` group to read from `/dev/input/event*` devices:
```bash
sudo usermod -aG input $USER
```
Then log out and back in for the change to take effect.

BusyGraph watches `/dev/input` for hotplug events, so Bluetooth and USB keyboards, mice, and touchpads are picked up automatically after connecting or reconnecting.

### Dashboard

Click "Open Dashboard" in the system tray menu, or navigate to:
[http://127.0.0.1:2112/dashboard](http://127.0.0.1:2112/dashboard)

### Metrics

Prometheus metrics are available at:
[http://127.0.0.1:2112/metrics](http://127.0.0.1:2112/metrics)

Exported BusyGraph metrics:

| Metric | Type | Labels | Description |
| :--- | :--- | :--- | :--- |
| `busygraph_keystrokes_total` | Counter | — | Aggregate number of keystrokes recorded (no per-key labels, preserving typing privacy). |
| `busygraph_mouse_distance_pixels_total` | Counter | — | Total mouse/touchpad movement distance in pixels. |
| `busygraph_mouse_clicks_total` | Counter | `button="left"\|"right"` | Total mouse clicks partitioned by button. |
| `busygraph_mouse_scroll_units_total` | Counter | — | Total mouse scroll units recorded. |
| `busygraph_videocall_in_call` | Gauge | — | `1` when currently in a video call, `0` otherwise. |
| `busygraph_videocall_camera_active` | Gauge | — | `1` when the camera is currently active, `0` otherwise. |
| `busygraph_videocall_microphone_active` | Gauge | — | `1` when the microphone is currently active, `0` otherwise. |

## Data Location

BusyGraph stores its data in a SQLite database located at:

-   **Linux/macOS**: `$XDG_DATA_HOME/busygraph/<hostname>.db` (usually `~/.local/share/busygraph/<hostname>.db`)

On first run, if a legacy `busygraph.db` exists it is automatically renamed to `<hostname>.db`.

### Multi-Machine Federation

If you use BusyGraph on multiple machines, you can consolidate all their data into a single dashboard view. Each machine names its database after its hostname (e.g. `laptop.db`, `desktop.db`). Sync the data directory between machines using [Syncthing](https://syncthing.net/), rsync, or any file sync tool so that all `*.db` files end up in the same directory on each machine.

BusyGraph automatically discovers and attaches any peer `*.db` files it finds in the data directory (every 30 seconds). Read queries (dashboard, heatmaps, stats) combine data from all attached databases via `UNION ALL` views. Writes always go to the local machine's own database only, so there are no conflicts.

**Setup:**

1. Install BusyGraph on each machine and run it once so it creates `<hostname>.db`.
2. Configure Syncthing (or similar) to sync `~/.local/share/busygraph/` across your machines.
3. That's it — the dashboard will show combined activity from all machines within 30 seconds of a new DB file appearing.

## Contributing

Pull requests are welcome. For major changes, please open an issue first to discuss what you would like to change.

## License

[MIT](LICENSE)
