# deko

Stream your screen to any browser on your local network — phone, tablet, laptop, or TV — with no app to install.

- **Instant setup:** Run `deko`, scan the QR code, and you're live.
- **Smooth & responsive:** Hardware-accelerated video encoding (Intel VA-API on Linux, VideoToolbox on macOS, Media Foundation / NVENC on Windows, with automatic CPU fallback).
- **Audio included:** Streams desktop audio alongside video on Linux and Windows.
- **Private by default:** Generates a fresh access token on every launch (embedded in the QR code and URL).

---

## Install

The installer downloads `deko`, verifies its checksum, installs runtime dependencies where needed, and clears macOS Gatekeeper quarantine automatically. **macOS requires zero external dependencies** (no Homebrew, Python, or GStreamer).

**macOS & Linux:**
```bash
curl -fsSL https://raw.githubusercontent.com/victoremeka/deko/main/install.sh | sh
```

**Windows (PowerShell):**
```powershell
irm https://raw.githubusercontent.com/victoremeka/deko/main/install.ps1 | iex
```

<details>
<summary>Manual install or build from source</summary>

Download a prebuilt archive from [Releases](https://github.com/victoremeka/deko/releases), or build with Go 1.24+:

```bash
git clone https://github.com/victoremeka/deko.git
cd deko
go build -o ~/.local/bin/deko .
```

**Runtime dependencies:**
- **macOS:** None — uses Apple AVFoundation and VideoToolbox directly (Intel & Apple Silicon)
- **Ubuntu / Debian:** `sudo apt install gstreamer1.0-tools gstreamer1.0-plugins-good gstreamer1.0-plugins-bad gstreamer1.0-plugins-ugly gstreamer1.0-pipewire python3-gi gir1.2-gstreamer-1.0 intel-media-va-driver-non-free`
- **Fedora:** `sudo dnf install gstreamer1 gstreamer1-plugins-good gstreamer1-plugins-bad-free gstreamer1-plugins-ugly-free gstreamer1-plugin-pipewire python3-gobject intel-media-driver`
- **Arch:** `sudo pacman -S gstreamer gst-plugins-good gst-plugins-bad gst-plugins-ugly gst-plugin-pipewire python-gobject intel-media-driver`
- **Windows:** [GStreamer MSVC runtime](https://gstreamer.freedesktop.org/download/) (Complete) + Python 3 with `PyGObject`

</details>

---

## Usage

```bash
deko
```

1. Allow screen capture when prompted by your OS.
2. Scan the QR code from your phone/tablet, or open the printed URL in any browser on the same Wi-Fi/LAN.
3. In the browser, press **`f`** for fullscreen, **`m`** to mute/unmute, or **`c`** to show a clock overlay.

### Examples

```bash
# Higher quality on fast 5 GHz Wi-Fi or Ethernet
deko -bitrate 8000 -max-delay 15

# Skip the access token on a trusted home network
deko -no-auth

# Set your own token
deko -token studio

# Run a 60 fps test pattern without sharing your screen
deko -test
```

### Options

| Flag | Default | Description |
|---|---|---|
| `-port` | `8080` | HTTP port (works in every browser) |
| `-tls-port` | `8443` | HTTPS port for WebCodecs mode (`0` to disable) |
| `-width` | `1920` | Output width in pixels |
| `-height` | `1080` | Output height in pixels |
| `-fps` | `60` | Target frame rate |
| `-bitrate` | `4000` | Maximum video bitrate (kbps) |
| `-min-bitrate` | `1500` | Minimum video bitrate (kbps) when adapting to Wi-Fi |
| `-max-delay` | `50` | Max buffering in ms (lower for 5 GHz/Ethernet, higher for crowded Wi-Fi) |
| `-max-viewers` | `8` | Maximum simultaneous viewers |
| `-audio` | `true` | Include system audio |
| `-token` | *(random)* | Custom access token |
| `-no-auth` | `false` | Disable access token requirement |
| `-no-qr` | `false` | Hide the terminal QR code |
| `-tls-cert` | *(auto)* | Path to a custom TLS certificate |
| `-tls-key` | *(auto)* | Path to a custom TLS private key |
| `-test` | `false` | Stream a built-in animated test pattern |
| `-version` | `false` | Print version and exit |

---

## License

[MIT](LICENSE)
