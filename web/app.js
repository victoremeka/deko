'use strict';

const video = document.getElementById('video');
const canvas = document.getElementById('canvas');
const ctx = canvas.getContext('2d', { alpha: false, desynchronized: true });
const dotEl = document.getElementById('dot');
const modeBadge = document.getElementById('modeBadge');
const statusEl = document.getElementById('status');
const statsEl = document.getElementById('stats');
const modeBtn = document.getElementById('modeBtn');
const muteBtn = document.getElementById('muteBtn');
const clkBtn = document.getElementById('clkBtn');
const fsBtn = document.getElementById('fsBtn');
const clockEl = document.getElementById('clock');
const hud = document.getElementById('hud');
const authModal = document.getElementById('authModal');
const authForm = document.getElementById('authForm');
const tokenInput = document.getElementById('tokenInput');
const authErr = document.getElementById('authErr');

const hasWebCodecs = typeof window.VideoDecoder === 'function' && window.isSecureContext;
const qs = new URLSearchParams(location.search);
let mode = qs.get('mode') || (hasWebCodecs ? 'webcodecs' : 'webrtc');

let serverCfg = { tlsPort: 0, authRequired: false };
let token = qs.get('token') || sessionStorage.getItem('deko_token') || '';
if (token) {
  sessionStorage.setItem('deko_token', token);
}

let sessionEpoch = 0;
let pc = null;
let ws = null;
let decoder = null;
let rafId = null;
let renderQueue = [];
let statsInterval = null;
let reconnectTimer = null;
let offerAbortCtrl = null;
let hideTimer = null;
let clockRaf = null;

function showHud() {
  hud.classList.remove('hidden');
  clearTimeout(hideTimer);
  hideTimer = setTimeout(() => {
    if (dotEl.classList.contains('live')) hud.classList.add('hidden');
  }, 4000);
}

function updateFSLabel() {
  fsBtn.textContent = document.fullscreenElement ? 'Exit' : 'Fullscreen';
}
document.addEventListener('fullscreenchange', updateFSLabel);

function toggleFS() {
  if (!document.fullscreenElement) {
    const req =
      document.documentElement.requestFullscreen ||
      document.documentElement.webkitRequestFullscreen;
    if (req) {
      Promise.resolve(req.call(document.documentElement)).catch(() => {});
    } else if (typeof video.webkitEnterFullscreen === 'function') {
      video.webkitEnterFullscreen();
    }
  } else if (document.exitFullscreen) {
    document.exitFullscreen().catch(() => {});
  }
}

function toggleMute() {
  video.muted = !video.muted;
  muteBtn.textContent = video.muted ? 'Unmute' : 'Mute';
  if (!video.muted) video.play().catch(() => {});
}

function toggleClock() {
  if (clockRaf) {
    cancelAnimationFrame(clockRaf);
    clockRaf = null;
    clockEl.style.display = 'none';
    return;
  }
  clockEl.style.display = 'block';
  const pad = (n, w = 2) => String(n).padStart(w, '0');
  const tick = () => {
    const d = new Date();
    clockEl.textContent = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}.${pad(d.getMilliseconds(), 3)}`;
    clockRaf = requestAnimationFrame(tick);
  };
  tick();
}

function showAuthPrompt(msg) {
  cleanup();
  authErr.textContent = msg || '';
  authModal.classList.remove('hidden');
  tokenInput.value = token;
  tokenInput.focus();
}

function hideAuthPrompt() {
  authModal.classList.add('hidden');
  authErr.textContent = '';
}

function switchMode() {
  if (mode === 'webrtc') {
    if (!hasWebCodecs) {
      if (location.protocol === 'http:' && serverCfg.tlsPort > 0) {
        const params = new URLSearchParams({ mode: 'webcodecs' });
        if (token) params.set('token', token);
        location.href = `https://${location.hostname}:${serverCfg.tlsPort}/?${params.toString()}`;
        return;
      }
      statusEl.textContent = 'WebCodecs requires HTTPS';
      showHud();
      return;
    }
    mode = 'webcodecs';
  } else {
    mode = 'webrtc';
  }
  start();
}

function cleanup() {
  sessionEpoch++;
  if (reconnectTimer) { clearTimeout(reconnectTimer); reconnectTimer = null; }
  if (statsInterval) { clearInterval(statsInterval); statsInterval = null; }
  if (offerAbortCtrl) { offerAbortCtrl.abort(); offerAbortCtrl = null; }
  if (rafId) { cancelAnimationFrame(rafId); rafId = null; }
  while (renderQueue.length > 0) {
    try { renderQueue.shift().close(); } catch (_) {}
  }
  if (pc) {
    pc.onconnectionstatechange = null;
    pc.onicecandidate = null;
    pc.onicegatheringstatechange = null;
    try { pc.close(); } catch (_) {}
    pc = null;
  }
  if (ws) {
    ws.onmessage = null;
    ws.onclose = null;
    try { ws.close(); } catch (_) {}
    ws = null;
  }
  if (decoder) {
    try { decoder.close(); } catch (_) {}
    decoder = null;
  }
  video.srcObject = null;
  video.classList.remove('active');
  canvas.classList.remove('active');
}

function extractCodecFromAnnexB(u8) {
  for (let i = 0; i < u8.length - 6; i++) {
    if (u8[i] === 0 && u8[i + 1] === 0) {
      let off = 0;
      if (u8[i + 2] === 1) off = i + 3;
      else if (u8[i + 2] === 0 && u8[i + 3] === 1) off = i + 4;
      if (off > 0 && (u8[off] & 0x1f) === 7 && off + 3 < u8.length) {
        const hex = (b) => b.toString(16).padStart(2, '0');
        return `avc1.${hex(u8[off + 1])}${hex(u8[off + 2])}${hex(u8[off + 3])}`;
      }
    }
  }
  return 'avc1.42e02a';
}

function startWebCodecs() {
  cleanup();
  const epoch = sessionEpoch;

  canvas.classList.add('active');
  modeBadge.textContent = 'WebCodecs';
  modeBadge.className = 'badge wc';
  modeBtn.textContent = 'WebRTC';
  muteBtn.style.display = 'none';
  dotEl.className = 'dot';
  statusEl.textContent = 'Connecting…';
  statsEl.textContent = '';
  showHud();

  const proto = location.protocol === 'https:' ? 'wss' : 'ws';
  const wsUrl = token
    ? `${proto}://${location.host}/ws?token=${encodeURIComponent(token)}`
    : `${proto}://${location.host}/ws`;
  ws = new WebSocket(wsUrl);
  ws.binaryType = 'arraybuffer';

  let configured = false;
  let waitingKey = true;
  let framesRendered = 0;
  let bytesIn = 0;
  let lastStatTs = performance.now();
  let lastDecMs = 0;
  const pendingTs = new Map();
  let seq = 0;
  let connectedOnce = false;

  const paintLoop = () => {
    if (epoch !== sessionEpoch || mode !== 'webcodecs') return;
    if (renderQueue.length > 0) {
      while (renderQueue.length > 2) {
        renderQueue.shift().close();
      }
      const frame = renderQueue.shift();
      if (canvas.width !== frame.displayWidth || canvas.height !== frame.displayHeight) {
        canvas.width = frame.displayWidth;
        canvas.height = frame.displayHeight;
      }
      ctx.drawImage(frame, 0, 0);
      frame.close();
      framesRendered++;
    }
    rafId = requestAnimationFrame(paintLoop);
  };
  rafId = requestAnimationFrame(paintLoop);

  const initDecoder = (codec, hwMode) => {
    if (decoder) {
      try { decoder.close(); } catch (_) {}
      decoder = null;
    }
    decoder = new VideoDecoder({
      output: (frame) => {
        if (epoch !== sessionEpoch) {
          frame.close();
          return;
        }
        const startMs = pendingTs.get(frame.timestamp);
        if (startMs != null) {
          lastDecMs = performance.now() - startMs;
          pendingTs.delete(frame.timestamp);
          if (pendingTs.size > 16) pendingTs.clear();
        }
        renderQueue.push(frame);
        if (!connectedOnce) {
          connectedOnce = true;
          dotEl.className = 'dot live';
          statusEl.textContent = 'Live';
          showHud();
        }
      },
      error: (err) => {
        if (epoch !== sessionEpoch) return;
        console.error('VideoDecoder error:', err);
        if (hwMode === 'prefer-hardware') {
          configured = false;
          waitingKey = true;
          initDecoder(codec, 'prefer-software');
        } else {
          mode = 'webrtc';
          start();
        }
      },
    });
    decoder.configure({
      codec,
      optimizeForLatency: true,
      hardwareAcceleration: hwMode,
    });
    configured = true;
  };

  ws.onmessage = (ev) => {
    if (epoch !== sessionEpoch || !(ev.data instanceof ArrayBuffer)) return;
    const u8 = new Uint8Array(ev.data);
    if (u8.length <= 9) return;
    bytesIn += u8.length;

    const isKey = (u8[0] & 1) === 1;
    const h264 = u8.subarray(9);

    if (!configured) {
      if (!isKey) return;
      initDecoder(extractCodecFromAnnexB(h264), 'prefer-hardware');
    }
    if (!decoder || decoder.state !== 'configured') return;
    if (waitingKey) {
      if (!isKey) return;
      waitingKey = false;
    }

    const ts = ++seq * 16667;
    pendingTs.set(ts, performance.now());
    try {
      decoder.decode(new EncodedVideoChunk({
        type: isKey ? 'key' : 'delta',
        timestamp: ts,
        data: h264,
      }));
    } catch (_) {
      waitingKey = true;
    }
  };

  ws.onclose = () => {
    if (epoch !== sessionEpoch || mode !== 'webcodecs') return;
    if (!connectedOnce && serverCfg.authRequired) {
      showAuthPrompt('Invalid access token.');
      return;
    }
    dotEl.className = 'dot err';
    statusEl.textContent = 'Reconnecting…';
    showHud();
    reconnectTimer = setTimeout(() => {
      if (epoch === sessionEpoch && mode === 'webcodecs') startWebCodecs();
    }, 1000);
  };

  statsInterval = setInterval(() => {
    if (epoch !== sessionEpoch) return;
    const now = performance.now();
    const dt = (now - lastStatTs) / 1000;
    if (dt <= 0) return;
    const fps = Math.round(framesRendered / dt);
    const mbps = ((bytesIn * 8) / (dt * 1e6)).toFixed(1);
    framesRendered = 0;
    bytesIn = 0;
    lastStatTs = now;
    if (canvas.width <= 0) return;
    statsEl.textContent = `${canvas.width}×${canvas.height} · ${fps} fps · ${mbps} Mbps · ${lastDecMs.toFixed(1)} ms`;
  }, 1000);
}

async function startWebRTC() {
  cleanup();
  const epoch = sessionEpoch;

  video.classList.add('active');
  modeBadge.textContent = 'WebRTC';
  modeBadge.className = 'badge';
  modeBtn.textContent = hasWebCodecs ? 'WebCodecs' : 'HTTPS';
  modeBtn.style.display = hasWebCodecs || serverCfg.tlsPort > 0 ? '' : 'none';
  muteBtn.style.display = '';
  dotEl.className = 'dot';
  statusEl.textContent = 'Connecting…';
  statsEl.textContent = '';
  showHud();

  pc = new RTCPeerConnection({ iceServers: [] });
  pc.addTransceiver('video', { direction: 'recvonly' });
  pc.addTransceiver('audio', { direction: 'recvonly' });

  const stream = new MediaStream();
  video.srcObject = stream;
  pc.ontrack = (ev) => {
    if (epoch !== sessionEpoch) return;
    stream.addTrack(ev.track);
    video.play().catch(() => {});
  };

  pc.onconnectionstatechange = () => {
    if (epoch !== sessionEpoch || !pc) return;
    if (pc.connectionState === 'connected') {
      dotEl.className = 'dot live';
      statusEl.textContent = 'Live';
      showHud();
    } else if (pc.connectionState === 'failed' || pc.connectionState === 'disconnected') {
      dotEl.className = 'dot err';
      statusEl.textContent = 'Reconnecting…';
      showHud();
      reconnectTimer = setTimeout(() => {
        if (epoch === sessionEpoch && mode === 'webrtc') start();
      }, 1000);
    } else if (pc.connectionState === 'connecting') {
      statusEl.textContent = 'Connecting…';
    }
  };

  const offer = await pc.createOffer();
  if (epoch !== sessionEpoch) return;
  await pc.setLocalDescription(offer);

  await new Promise((resolve) => {
    if (!pc || pc.iceGatheringState === 'complete') return resolve();
    const timer = setTimeout(resolve, 150);
    pc.onicecandidate = (e) => {
      if (e.candidate && e.candidate.candidate.includes(' udp ')) {
        clearTimeout(timer);
        setTimeout(resolve, 20);
      }
    };
    pc.onicegatheringstatechange = () => {
      if (!pc || pc.iceGatheringState === 'complete') {
        clearTimeout(timer);
        resolve();
      }
    };
  });
  if (epoch !== sessionEpoch || !pc) return;

  offerAbortCtrl = new AbortController();
  const headers = { 'Content-Type': 'application/json' };
  if (token) headers['X-Deko-Token'] = token;

  const resp = await fetch('/offer', {
    method: 'POST',
    headers,
    body: JSON.stringify(pc.localDescription),
    signal: offerAbortCtrl.signal,
  });
  if (epoch !== sessionEpoch || !pc) return;
  if (resp.status === 401) {
    showAuthPrompt('Invalid access token.');
    return;
  }
  if (!resp.ok) throw new Error('Signaling ' + resp.status);

  const answer = await resp.json();
  if (epoch !== sessionEpoch || !pc) return;
  await pc.setRemoteDescription(new RTCSessionDescription(answer));

  let lastBytes = 0;
  let lastTs = 0;
  let lastJbDelay = 0;
  let lastJbCount = 0;

  statsInterval = setInterval(async () => {
    if (epoch !== sessionEpoch || !pc || pc.connectionState !== 'connected') return;
    try {
      const stats = await pc.getStats();
      stats.forEach((r) => {
        if (r.type === 'inbound-rtp' && r.kind === 'video') {
          const now = r.timestamp;
          const mbps = lastTs && now > lastTs
            ? (((r.bytesReceived - lastBytes) * 8) / ((now - lastTs) * 1000)).toFixed(1)
            : '0.0';
          lastBytes = r.bytesReceived;
          lastTs = now;
          const fps = r.framesPerSecond ? Math.round(r.framesPerSecond) : 0;
          let bufMs = '';
          if (r.jitterBufferDelay != null && r.jitterBufferEmittedCount > lastJbCount) {
            bufMs = ` · ${(((r.jitterBufferDelay - lastJbDelay) / (r.jitterBufferEmittedCount - lastJbCount)) * 1000).toFixed(0)} ms`;
            lastJbDelay = r.jitterBufferDelay;
            lastJbCount = r.jitterBufferEmittedCount;
          }
          if (video.videoWidth <= 0) return;
          statsEl.textContent = `${video.videoWidth}×${video.videoHeight} · ${fps} fps · ${mbps} Mbps${bufMs}`;
        }
      });
    } catch (_) {}
  }, 1000);
}

function start() {
  if (serverCfg.authRequired && !token) {
    showAuthPrompt('');
    return;
  }
  hideAuthPrompt();
  if (mode === 'webcodecs') {
    startWebCodecs();
  } else {
    const epoch = sessionEpoch + 1;
    startWebRTC().catch((e) => {
      if (e && e.name === 'AbortError') return;
      if (epoch !== sessionEpoch) return;
      dotEl.className = 'dot err';
      statusEl.textContent = 'Reconnecting…';
      showHud();
      reconnectTimer = setTimeout(() => {
        if (epoch === sessionEpoch && mode === 'webrtc') start();
      }, 1500);
    });
  }
}

modeBtn.addEventListener('click', switchMode);
muteBtn.addEventListener('click', toggleMute);
clkBtn.addEventListener('click', toggleClock);
fsBtn.addEventListener('click', toggleFS);
document.addEventListener('mousemove', showHud);
document.addEventListener('click', showHud);
document.addEventListener('keydown', (e) => {
  if (!authModal.classList.contains('hidden')) return;
  showHud();
  if (e.key === 'f' || e.key === 'Enter') toggleFS();
  if (e.key === 'm') toggleMute();
  if (e.key === 'c') toggleClock();
});
authForm.addEventListener('submit', (e) => {
  e.preventDefault();
  const val = tokenInput.value.trim();
  if (!val) return;
  token = val;
  sessionStorage.setItem('deko_token', token);
  start();
});

fetch('/config')
  .then((r) => (r.ok ? r.json() : serverCfg))
  .then((cfg) => {
    serverCfg = cfg;
    start();
  })
  .catch(() => start());
