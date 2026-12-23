"""Live-controllable GStreamer helper for deko.

Reads newline-delimited commands from stdin:
  KEYFRAME       -> injects an upstream GstForceKeyUnit event for instant IDR
  BITRATE <kbps> -> dynamically updates encoder bitrate and 100ms CPB size
  QUIT           -> cleanly stops the GLib MainLoop and transitions to NULL
"""

import signal
import sys
import threading
import time
import gi

gi.require_version("GLib", "2.0")
gi.require_version("Gst", "1.0")
from gi.repository import GLib, Gst


def main() -> int:
    if len(sys.argv) < 2 or not sys.argv[1].strip():
        print("[gst-helper] ERROR: missing GStreamer pipeline description", file=sys.stderr, flush=True)
        return 2

    Gst.init(None)

    pipeline_desc = sys.argv[1]
    try:
        pipeline = Gst.parse_launch(pipeline_desc)
    except GLib.Error as exc:
        print(f"[gst-helper] ERROR: parse_launch failed: {exc}", file=sys.stderr, flush=True)
        return 1

    src = pipeline.get_by_name("src")
    enc = pipeline.get_by_name("enc")
    pay = pipeline.get_by_name("pay")
    has_cpb_prop = enc is not None and enc.find_property("cpb-size") is not None
    loop = GLib.MainLoop()

    stats_lock = threading.Lock()
    stats = {
        "in_frames": 0,
        "enc_frames": 0,
        "enc_bytes": 0,
        "last_enc": None,
        "max_gap_ms": 0.0,
        "last_log": time.monotonic(),
        "caps_logged": False,
    }

    def on_src_buf(pad, _info):
        caps_str = None
        with stats_lock:
            stats["in_frames"] += 1
            if not stats["caps_logged"]:
                caps = pad.get_current_caps()
                if caps:
                    caps_str = caps.to_string()
                    stats["caps_logged"] = True
        if caps_str:
            print(f"[gst] src caps: {caps_str}", file=sys.stderr, flush=True)
        return Gst.PadProbeReturn.OK

    def on_enc_buf(_pad, info):
        now = time.monotonic()
        buf = info.get_buffer()
        buf_size = buf.get_size() if buf else 0
        log_line = None
        with stats_lock:
            if stats["last_enc"] is not None:
                gap = (now - stats["last_enc"]) * 1000.0
                if gap > stats["max_gap_ms"]:
                    stats["max_gap_ms"] = gap
            stats["last_enc"] = now
            stats["enc_frames"] += 1
            stats["enc_bytes"] += buf_size
            dt = now - stats["last_log"]
            if dt >= 5.0:
                in_fps = stats["in_frames"] / dt
                enc_fps = stats["enc_frames"] / dt
                kbps = (stats["enc_bytes"] * 8.0) / (dt * 1000.0)
                log_line = (
                    f"[gst] in={in_fps:.1f}fps enc={enc_fps:.1f}fps "
                    f"max_gap={stats['max_gap_ms']:.1f}ms out={kbps:.0f}kbps"
                )
                stats["in_frames"] = 0
                stats["enc_frames"] = 0
                stats["enc_bytes"] = 0
                stats["max_gap_ms"] = 0.0
                stats["last_log"] = now
        if log_line:
            print(log_line, file=sys.stderr, flush=True)
        return Gst.PadProbeReturn.OK

    if src:
        src.get_static_pad("src").add_probe(Gst.PadProbeType.BUFFER, on_src_buf)
    if enc:
        enc.get_static_pad("src").add_probe(Gst.PadProbeType.BUFFER, on_enc_buf)

    def on_error(_bus, msg):
        err, debug = msg.parse_error()
        print(f"[gst-helper] ERROR: {err}: {debug}", file=sys.stderr, flush=True)
        loop.quit()

    def on_eos(_bus, _msg):
        print("[gst-helper] stream ended (EOS)", file=sys.stderr, flush=True)
        loop.quit()

    bus = pipeline.get_bus()
    bus.add_signal_watch()
    bus.connect("message::error", on_error)
    bus.connect("message::eos", on_eos)

    def on_signal():
        loop.quit()
        return False

    if hasattr(GLib, "unix_signal_add"):
        GLib.unix_signal_add(GLib.PRIORITY_DEFAULT, signal.SIGTERM, on_signal)
        GLib.unix_signal_add(GLib.PRIORITY_DEFAULT, signal.SIGINT, on_signal)

    def control_loop():
        for raw in sys.stdin:
            cmd = raw.strip()
            if not cmd:
                continue
            if cmd == "KEYFRAME":
                def _do_kf():
                    if pay:
                        ev = Gst.Event.new_custom(
                            Gst.EventType.CUSTOM_UPSTREAM,
                            Gst.Structure.new_empty("GstForceKeyUnit"),
                        )
                        pay.get_static_pad("src").send_event(ev)
                    return False
                GLib.idle_add(_do_kf)
            elif cmd.startswith("BITRATE "):
                parts = cmd.split()
                if len(parts) < 2:
                    continue
                try:
                    kbps = int(parts[1])
                except ValueError:
                    continue
                if kbps <= 0:
                    continue
                cpb = max(kbps // 10, 200)

                def _do_br(b=kbps, c=cpb):
                    if enc:
                        try:
                            enc.set_property("bitrate", b)
                        except Exception as exc:
                            print(f"[gst-helper] bitrate update failed: {exc}", file=sys.stderr, flush=True)
                        if has_cpb_prop:
                            try:
                                enc.set_property("cpb-size", c)
                            except Exception as exc:
                                print(f"[gst-helper] cpb-size update failed: {exc}", file=sys.stderr, flush=True)
                    return False

                GLib.idle_add(_do_br)
            elif cmd == "QUIT":
                GLib.idle_add(loop.quit)
                return
        GLib.idle_add(loop.quit)

    threading.Thread(target=control_loop, daemon=True).start()
    pipeline.set_state(Gst.State.PLAYING)
    try:
        loop.run()
    finally:
        pipeline.set_state(Gst.State.NULL)
    return 0


if __name__ == "__main__":
    sys.exit(main())
