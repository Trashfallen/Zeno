// Соединение с одним другом: WebRTC напрямую между ПК.
//
// Сначала поднимается только канал данных (SDP маленький - код влезает в
// сообщение мессенджера). Как только канал открылся, тот, кто делал
// предложение, добавляет четыре медиа-слота (микрофон, камера, экран, звук
// экрана) и пересогласует соединение уже по этому каналу. Дальше звонок и
// трансляция только подменяют дорожки в слотах - без новых кодов.

import { api } from "./api.js";

export const SLOTS = ["mic", "cam", "screen", "sys"];

// запасной список, пока программа не проверила серверы сама (stun.go); российские первыми
export const DEFAULT_STUN = [
  "stun:stun.sipnet.net:3478",
  "stun:stun.sipnet.ru:5060",
  "stun:stun.zadarma.com:3478",
  "stun:stun.l.google.com:19302",
];
const OLD_DEFAULT_STUN = ["stun:stun.l.google.com:19302", "stun:stun1.l.google.com:19302",
  "stun:stun.cloudflare.com:3478", "stun:stun.sipnet.ru:3478"].join("\n");
export const isOldDefaultStun = (s) => s === OLD_DEFAULT_STUN;

export const SCREEN_PRESETS = {
  "720p30": { w: 1280, h: 720, fps: 30, kbps: 3500, label: "720p, 30 к/с" },
  "720p60": { w: 1280, h: 720, fps: 60, kbps: 5500, label: "720p, 60 к/с" },
  "1080p30": { w: 1920, h: 1080, fps: 30, kbps: 6000, label: "1080p, 30 к/с" },
  "1080p60": { w: 1920, h: 1080, fps: 60, kbps: 10000, label: "1080p, 60 к/с" },
  "1440p30": { w: 2560, h: 1440, fps: 30, kbps: 10000, label: "1440p, 30 к/с" },
  "1440p60": { w: 2560, h: 1440, fps: 60, kbps: 16000, label: "1440p, 60 к/с" },
  "source30": { w: 7680, h: 4320, fps: 30, kbps: 14000, label: "Исходное, 30 к/с" },
  "source60": { w: 7680, h: 4320, fps: 60, kbps: 20000, label: "Исходное, 60 к/с" },
};

export function gathered(pc, timeout = 4000) {
  return new Promise((resolve) => {
    if (pc.iceGatheringState === "complete") return resolve();
    const done = () => {
      if (pc.iceGatheringState === "complete") {
        pc.removeEventListener("icegatheringstatechange", done);
        resolve();
      }
    };
    pc.addEventListener("icegatheringstatechange", done);
    setTimeout(resolve, timeout);
  });
}

// gatheredAgain - то же после перезапуска ICE: сразу после setLocalDescription
// состояние еще «complete» от прошлого сбора, ждем, пока новый начнется и кончится.
function gatheredAgain(pc, timeout = 3000) {
  return new Promise((resolve) => {
    let started = pc.iceGatheringState !== "complete";
    const end = () => { pc.removeEventListener("icegatheringstatechange", on); resolve(); };
    const on = () => {
      if (pc.iceGatheringState !== "complete") started = true;
      else if (started) end();
    };
    pc.addEventListener("icegatheringstatechange", on);
    setTimeout(() => { if (!started) end(); }, 500); // новый сбор так и не начался
    setTimeout(end, timeout);
  });
}

// screenBitrates: с чего стартует оценка канала для трансляции. Без этого
// WebRTC начинает с ~300 кбит/с и несколько секунд (а то и минуту) режет
// кадры, пока разгонится.
function screenBitrates(sec) {
  const pts = [...sec.matchAll(/^a=rtpmap:(\d+) ([\w-]+)\//gm)]
    .filter((m) => !/^(rtx|red|ulpfec|flexfec-03)$/i.test(m[2])).map((m) => m[1]);
  const params = "x-google-start-bitrate=6000";
  for (const pt of pts) {
    const re = new RegExp("^a=fmtp:" + pt + " (.*?)\\r?$", "m");
    if (re.test(sec)) {
      sec = sec.replace(re, (all, p) => (p.includes("x-google-start-bitrate") ? all : "a=fmtp:" + pt + " " + p + ";" + params + "\r"));
    } else {
      sec = sec.replace(new RegExp("^(a=rtpmap:" + pt + " [^\\r\\n]*)", "m"), "$1\r\na=fmtp:" + pt + " " + params);
    }
  }
  return sec;
}

// tuneSDP настраивает Opus по m-секциям: первая аудио - голос (моно, FEC,
// битрейт из настроек), вторая - звук трансляции (стерео 128 кбит/с);
// вторая видео (экран) - стартовый битрейт.
export function tuneSDP(sdp, voiceKbps) {
  const parts = sdp.split(/(?=^m=)/m);
  let audioIdx = 0;
  let videoIdx = 0;
  return parts.map((sec) => {
    if (sec.startsWith("m=video")) return videoIdx++ === 1 ? screenBitrates(sec) : sec;
    if (!sec.startsWith("m=audio")) return sec;
    const which = audioIdx++;
    const m = sec.match(/a=rtpmap:(\d+) opus\/48000/i);
    if (!m) return sec;
    const pt = m[1];
    const want = which === 0
      ? { useinbandfec: "1", usedtx: "0", stereo: "0", "sprop-stereo": "0", maxaveragebitrate: String(voiceKbps * 1000) }
      : { useinbandfec: "1", usedtx: "0", stereo: "1", "sprop-stereo": "1", maxaveragebitrate: "128000" };
    const re = new RegExp("a=fmtp:" + pt + " ([^\\r\\n]*)");
    if (!re.test(sec)) return sec;
    return sec.replace(re, (_, params) => {
      const p = {};
      for (const kv of params.split(";")) {
        const [k, v] = kv.trim().split("=");
        if (k) p[k] = v;
      }
      Object.assign(p, want);
      return "a=fmtp:" + pt + " " + Object.entries(p).map(([k, v]) => k + "=" + v).join(";");
    });
  }).join("");
}

// ---------- перезапуск ICE ----------
// Связь рвется на ходу: роутер раз в полчаса продлевает адрес у провайдера и
// сбрасывает таблицу NAT, меняется сеть, засыпает Wi-Fi. Соединение при этом
// живое (ключи DTLS, канал данных, слоты медиа), умер только путь пакетов.
// Вместо нового соединения (звонок и трансляция обрываются) ищем новый путь
// в том же: предложение с новыми ufrag/pwd и кандидатами идет через канал
// пары на публичных серверах (канал данных в этот момент не доходит). Целиком
// SDP туда не влезает (ntfy - до 4 КБ), поэтому шлем только ICE и подставляем
// его в последнее описание друга.

// iceOf достает из SDP ufrag, pwd и UDP-кандидатов (с max-bundle путь один).
export function iceOf(sdp) {
  const ufrag = (sdp.match(/^a=ice-ufrag:(\S+)/m) || [])[1];
  const pwd = (sdp.match(/^a=ice-pwd:(\S+)/m) || [])[1];
  const first = sdp.split(/(?=^m=)/m)[1] || sdp;
  const seen = new Set();
  const cands = [];
  for (const m of first.matchAll(/^a=(candidate:[^\r\n]+)/gm)) {
    const c = m[1];
    if (!/ udp /i.test(c) || seen.has(c)) continue;
    seen.add(c);
    cands.push(c);
  }
  return { ufrag, pwd, cands: cands.slice(0, 10) };
}

// withIce подставляет новые ufrag/pwd во все секции, убирает старых
// кандидатов и кладет новых в первую медиа-секцию.
export function withIce(sdp, ice) {
  const nl = sdp.includes("\r\n") ? "\r\n" : "\n";
  return sdp.split(/(?=^m=)/m).map((sec, i) => {
    let out = sec
      .replace(/^a=ice-ufrag:\S+/gm, "a=ice-ufrag:" + ice.ufrag)
      .replace(/^a=ice-pwd:\S+/gm, "a=ice-pwd:" + ice.pwd)
      .replace(/^a=(candidate:|end-of-candidates)[^\r\n]*\r?\n/gm, "");
    if (i === 1 && ice.cands.length) {
      out = out.replace(/^(a=ice-pwd:[^\r\n]*\r?\n)/m, (l) => l + ice.cands.map((c) => "a=" + c + nl).join(""));
    }
    return out;
  }).join("");
}

const RESTART_AFTER = 1500; // «disconnected» часто проходит сам за секунду - ждем
const RESTART_RETRY = 9000; // нет связи после попытки - новая попытка
const RESTART_GIVEUP = 40000; // так и не нашли путь - по-старому: соединение заново

export class Peer extends EventTarget {
  // opts: { iceServers(), stunReady(), voiceKbps(), codec(), signal(kind, data) }
  constructor(friend, opts) {
    super();
    this.friend = friend;
    this.opts = opts;
    this.pc = null;
    this.dc = null;
    this.role = null;
    this.nonce = null;
    this.state = "offline"; // offline | offer | answer | connecting | connected | unstable
    this.tx = {};
    this.mediaReady = false;
    this.pending = {};
    this.negotiating = false;
    this.again = false;
  }

  emit(type, detail) { this.dispatchEvent(new CustomEvent(type, { detail })); }

  _setState(s) {
    if (this.state === s) return;
    this.state = s;
    this.emit("state", s);
  }

  get connected() { return this.state === "connected" || this.state === "unstable"; }

  _newPC() {
    const pc = new RTCPeerConnection({ iceServers: this.opts.iceServers(), bundlePolicy: "max-bundle", rtcpMuxPolicy: "require" });
    pc.onconnectionstatechange = () => {
      if (pc !== this.pc) return;
      const s = pc.connectionState;
      if (s === "closed") return this._lost("ice closed");
      if (s === "connected") {
        if (this.trouble) {
          const sec = ((Date.now() - this.trouble) / 1000).toFixed(1);
          this.emit("note", `связь восстановлена за ${sec} с` + (this.restarts ? `, перезапусков ICE: ${this.restarts}` : ""));
        }
        this._troubleEnd();
        if (this.state === "unstable") this._setState("connected");
        return;
      }
      if (s !== "disconnected" && s !== "failed") return;
      // соединения еще не было или друг не умеет перезапуск - по-старому
      if (!this.connected || !this.remoteRestart || !this.opts.signal) {
        if (s === "failed") this._lost("ice failed");
        else if (this.connected) this._setState("unstable");
        return;
      }
      this._setState("unstable");
      this._troubleStart(s === "failed" ? 0 : RESTART_AFTER);
    };
    pc.onicecandidate = (e) => {
      if (e.candidate && this.dc && this.dc.readyState === "open") this.send({ k: "ice", c: e.candidate.toJSON() });
    };
    this.pc = pc;
    return pc;
  }

  // ---------- коды ----------

  async makeOffer() {
    if (this.opts.stunReady) await this.opts.stunReady();
    this.close(true);
    this.role = "offerer";
    const pc = this._newPC();
    this._bindDC(pc.createDataChannel("zeno", { ordered: true }));
    await pc.setLocalDescription(await pc.createOffer());
    await gathered(pc);
    const r = await api("invite/make", { type: "offer", to: this.friend.id, sdp: pc.localDescription.sdp });
    this.nonce = r.nonce;
    this._setState("offer");
    return r.code;
  }

  async acceptOffer(inv) {
    if (this.opts.stunReady) await this.opts.stunReady();
    this.close(true);
    this.role = "answerer";
    const pc = this._newPC();
    pc.ondatachannel = (e) => this._bindDC(e.channel);
    await pc.setRemoteDescription({ type: "offer", sdp: inv.sdp });
    await pc.setLocalDescription(await pc.createAnswer());
    await gathered(pc);
    const r = await api("invite/make", { type: "answer", to: this.friend.id, nonce: inv.nonce, sdp: pc.localDescription.sdp });
    this._setState("answer");
    return r.code;
  }

  async acceptAnswer(inv) {
    if (this.role !== "offerer" || !this.pc || this.pc.signalingState !== "have-local-offer") {
      throw new Error("Сначала создайте свой код для этого друга, ответ приходит на него");
    }
    if (inv.nonce !== this.nonce) throw new Error("Это ответ на старый код. Попросите друга вставить ваш последний код");
    await this.pc.setRemoteDescription({ type: "answer", sdp: inv.sdp });
    this._setState("connecting");
  }

  // ---------- канал данных ----------

  _bindDC(dc) {
    this.dc = dc;
    dc.binaryType = "arraybuffer";
    dc.bufferedAmountLowThreshold = 1 << 20;
    dc.onopen = () => {
      if (dc !== this.dc) return;
      this._setState("connected");
      this.send({ k: "caps", iceRestart: 1 }); // старые версии такое сообщение пропускают
      if (this.role === "offerer") this._addMedia();
    };
    dc.onclose = () => { if (dc === this.dc) this._lost("канал закрыт"); };
    dc.onmessage = (e) => {
      if (e.data instanceof ArrayBuffer) return this.emit("binary", e.data); // кусок файла
      let m;
      try { m = JSON.parse(e.data); } catch (err) { return; }
      if (m.k === "sdp") this._onSDP(m.d).catch((err) => console.warn("sdp", err));
      else if (m.k === "ice") this.pc && this.pc.addIceCandidate(m.c).catch(() => {});
      else if (m.k === "caps") this.remoteRestart = !!m.iceRestart;
      else if (m.k === "sig") this.onSignal(m.kind, m.d).catch((err) => this.emit("note", "перезапуск ICE: " + err.message));
      else this.emit("message", m);
    };
  }

  send(obj) {
    if (!this.dc || this.dc.readyState !== "open") return false;
    this.dc.send(JSON.stringify(obj));
    return true;
  }

  // sendBinary шлет кусок файла. Если в канале уже много неотправленного -
  // ждет, пока уйдет: иначе файл забьет очередь и чат встанет за ним.
  async sendBinary(buf) {
    const dc = this.dc;
    if (!dc || dc.readyState !== "open") throw new Error("соединение оборвалось");
    if (dc.bufferedAmount > 4 << 20) {
      await new Promise((resolve, reject) => {
        const done = () => { dc.removeEventListener("bufferedamountlow", done); dc.removeEventListener("close", fail); resolve(); };
        const fail = () => { dc.removeEventListener("bufferedamountlow", done); reject(new Error("соединение оборвалось")); };
        dc.addEventListener("bufferedamountlow", done);
        dc.addEventListener("close", fail);
      });
    }
    if (dc !== this.dc || dc.readyState !== "open") throw new Error("соединение оборвалось");
    dc.send(buf);
  }

  // ---------- медиа ----------

  _addMedia() {
    const pc = this.pc;
    pc.onnegotiationneeded = () => this._renegotiate();
    for (const slot of SLOTS) {
      this.tx[slot] = pc.addTransceiver(slot === "mic" || slot === "sys" ? "audio" : "video", { direction: "sendrecv" });
    }
    this._codecPrefs();
  }

  _codecPrefs() {
    const want = { h264: "video/H264", vp9: "video/VP9", av1: "video/AV1", vp8: "video/VP8" }[this.opts.codec()];
    if (!want || !window.RTCRtpReceiver || !RTCRtpReceiver.getCapabilities) return;
    const caps = (RTCRtpReceiver.getCapabilities("video") || {}).codecs || [];
    const first = caps.filter((c) => c.mimeType === want);
    if (!first.length) return;
    const list = [...first, ...caps.filter((c) => c.mimeType !== want)];
    for (const s of ["cam", "screen"]) {
      try { this.tx[s] && this.tx[s].setCodecPreferences(list); } catch (e) { /* старый движок */ }
    }
  }

  async _renegotiate() {
    if (this.role !== "offerer" || !this.dc || this.dc.readyState !== "open") return;
    if (this.negotiating || this.restartId) { this.again = true; return; }
    this.negotiating = true;
    try {
      const offer = await this.pc.createOffer();
      const sdp = tuneSDP(offer.sdp, this.opts.voiceKbps());
      await this.pc.setLocalDescription({ type: "offer", sdp });
      this.send({ k: "sdp", d: { type: "offer", sdp } });
    } catch (e) {
      this.negotiating = false;
      console.warn("renegotiate", e);
    }
  }

  async _onSDP(d) {
    const pc = this.pc;
    if (!pc) return;
    if (d.type === "offer") {
      await pc.setRemoteDescription(d);
      const trs = pc.getTransceivers().filter((t) => t.mid !== null);
      SLOTS.forEach((slot, i) => {
        if (trs[i]) {
          this.tx[slot] = trs[i];
          trs[i].direction = "sendrecv";
        }
      });
      this._codecPrefs();
      const answer = await pc.createAnswer();
      const sdp = tuneSDP(answer.sdp, this.opts.voiceKbps());
      await pc.setLocalDescription({ type: "answer", sdp });
      this.send({ k: "sdp", d: { type: "answer", sdp } });
      this._mediaUp();
    } else if (d.type === "answer") {
      await pc.setRemoteDescription(d);
      this.negotiating = false;
      this._mediaUp();
      if (this.again) {
        this.again = false;
        this._renegotiate();
      }
    }
  }

  async _mediaUp() {
    if (this.mediaReady || !SLOTS.every((s) => this.tx[s])) return;
    this.mediaReady = true;
    for (const [slot, track] of Object.entries(this.pending)) {
      await this.tx[slot].sender.replaceTrack(track).catch(() => {});
    }
    this.pending = {};
    this.emit("media");
  }

  remoteTrack(slot) {
    const t = this.tx[slot];
    return t && t.receiver ? t.receiver.track : null;
  }

  async setTrack(slot, track) {
    if (!this.mediaReady) {
      this.pending[slot] = track;
      return;
    }
    await this.tx[slot].sender.replaceTrack(track);
  }

  // tuneSender: битрейт, частота кадров, масштаб, приоритет, что жертвовать при нехватке канала
  async tuneSender(slot, enc, degradation) {
    const t = this.tx[slot];
    if (!t) return;
    const p = t.sender.getParameters();
    if (!p.encodings || !p.encodings.length) p.encodings = [{}];
    Object.assign(p.encodings[0], enc);
    if (degradation) p.degradationPreference = degradation;
    try {
      await t.sender.setParameters(p);
    } catch (e) {
      // maintain-framerate-and-resolution знают не все версии движка - тогда balanced
      if (degradation !== "maintain-framerate-and-resolution") return console.warn("setParameters", slot, e);
      p.degradationPreference = "balanced";
      try { await t.sender.setParameters(p); } catch (e2) { console.warn("setParameters", slot, e2); }
    }
  }

  // ---------- статистика ----------

  async stats() {
    if (!this.pc) return null;
    const r = await this.pc.getStats();
    const out = { rtt: null, route: null, path: null, availOut: null, out: {}, in: {}, src: {}, remoteIn: {}, codecs: {} };
    let pair = null;
    r.forEach((s) => {
      if (s.type === "transport" && s.selectedCandidatePairId) pair = r.get(s.selectedCandidatePairId);
    });
    if (!pair) r.forEach((s) => { if (s.type === "candidate-pair" && s.nominated && s.state === "succeeded") pair = s; });
    if (pair) {
      if (pair.currentRoundTripTime != null) out.rtt = Math.round(pair.currentRoundTripTime * 1000);
      const l = r.get(pair.localCandidateId);
      const rm = r.get(pair.remoteCandidateId);
      const types = [l && l.candidateType, rm && rm.candidateType];
      out.route = types.includes("relay") ? "relay" : (types[0] === "host" && types[1] === "host" ? "lan" : "direct");
      out.availOut = pair.availableOutgoingBitrate || null;
      const cand = (c) => c ? `${c.address || c.ip || "?"} ${c.candidateType}${c.relayProtocol ? "/" + c.relayProtocol : ""}` : "?";
      out.path = { local: cand(l), remote: cand(rm) };
    }
    const midSlot = {};
    for (const [k, t] of Object.entries(this.tx)) if (t.mid !== null) midSlot[t.mid] = k;
    r.forEach((s) => {
      if (s.type === "outbound-rtp" && midSlot[s.mid]) {
        out.out[midSlot[s.mid]] = s;
        if (s.mediaSourceId) out.src[midSlot[s.mid]] = r.get(s.mediaSourceId); // кадры с захвата экрана
      }
      if (s.type === "inbound-rtp" && midSlot[s.mid]) out.in[midSlot[s.mid]] = s;
      if (s.type === "remote-inbound-rtp" && s.localId) out.remoteIn[s.localId] = s; // что друг сообщает о нашем потоке
      if (s.type === "codec") out.codecs[s.id] = s.mimeType;
    });
    return out;
  }

  // ---------- перезапуск ICE ----------

  // _troubleStart: путь пропал. Предлагает новый тот, кто делал первое
  // предложение; второй только просит его об этом (вдруг тот обрыва не видит).
  _troubleStart(delay) {
    if (!this.trouble) {
      this.trouble = Date.now();
      this.restarts = 0;
      this.emit("note", "путь пропал (" + this.pc.connectionState + "), ищу новый");
      this.giveUp = setTimeout(() => {
        if (this.pc && this.pc.connectionState === "connected") return this._troubleEnd();
        this.emit("note", `новый путь не нашелся за ${RESTART_GIVEUP / 1000} с, соединяюсь заново`);
        this._lost("ice restart не помог");
      }, RESTART_GIVEUP);
    }
    if (this.restartTimer) return;
    this.restartTimer = setTimeout(() => {
      this.restartTimer = null;
      if (!this.pc) return;
      if (this.pc.connectionState === "connected") return this._troubleEnd(); // вернулось без события
      if (this.role === "offerer") this._iceRestart().catch((e) => this.emit("note", "перезапуск ICE: " + e.message));
      else this._signal("ice-kick", {});
      this._troubleStart(RESTART_RETRY); // следующая попытка, если эта не помогла
    }, delay);
  }

  _troubleEnd() {
    clearTimeout(this.restartTimer);
    clearTimeout(this.giveUp);
    this.restartTimer = this.giveUp = null;
    this.trouble = 0;
  }

  _signal(kind, obj) {
    // канал данных мог и выжить (обрыв только в одну сторону) - шлем и по нему
    this.send({ k: "sig", kind, d: obj });
    this.opts.signal(kind, JSON.stringify(obj)).catch(() => {});
  }

  async _iceRestart() {
    const pc = this.pc;
    if (!pc || !pc.currentRemoteDescription) return;
    if (pc.signalingState === "have-local-offer") {
      // прошлое предложение (перезапуск или пересогласование медиа) осталось без ответа
      if (this.negotiating) this.again = true;
      this.negotiating = false;
      await pc.setLocalDescription({ type: "rollback" });
    }
    if (pc.signalingState !== "stable") return;
    this.restarts = (this.restarts || 0) + 1;
    const id = Date.now();
    this.restartId = id;
    const offer = await pc.createOffer({ iceRestart: true });
    await pc.setLocalDescription({ type: "offer", sdp: tuneSDP(offer.sdp, this.opts.voiceKbps()) });
    await gatheredAgain(pc);
    if (pc !== this.pc || this.restartId !== id) return;
    const ice = iceOf(pc.localDescription.sdp);
    this.emit("note", `перезапуск ICE ${this.restarts}: кандидатов ${ice.cands.length}`);
    this._signal("ice-offer", { id, ...ice });
    // ответа нет (связь вернулась сама, друг не получил) - не держим пересогласование медиа
    setTimeout(async () => {
      if (pc !== this.pc || this.restartId !== id || pc.signalingState !== "have-local-offer") return;
      this.restartId = null;
      await pc.setLocalDescription({ type: "rollback" }).catch(() => {});
      if (this.again && pc.connectionState === "connected") {
        this.again = false;
        this._renegotiate();
      }
    }, 15000);
  }

  // onSignal: событие перезапуска от друга (через канал пары или канал данных).
  async onSignal(kind, data) {
    const pc = this.pc;
    if (!pc || !this.connected) return;
    const m = typeof data === "string" ? JSON.parse(data) : data;
    if (kind === "ice-kick") {
      if (this.role === "offerer" && Date.now() - (this.kickAt || 0) > 3000) {
        this.kickAt = Date.now();
        this.emit("note", "друг потерял путь, ищу новый");
        this._iceRestart().catch((e) => this.emit("note", "перезапуск ICE: " + e.message));
      }
    } else if (kind === "ice-offer") {
      if (this.role === "offerer" || !m.ufrag || !(m.id > (this.restartIn || 0))) return;
      this.restartIn = m.id;
      if (!pc.currentRemoteDescription) return;
      if (pc.signalingState !== "stable") await pc.setLocalDescription({ type: "rollback" }).catch(() => {});
      await pc.setRemoteDescription({ type: "offer", sdp: withIce(pc.currentRemoteDescription.sdp, m) });
      const answer = await pc.createAnswer();
      await pc.setLocalDescription({ type: "answer", sdp: tuneSDP(answer.sdp, this.opts.voiceKbps()) });
      await gatheredAgain(pc);
      if (pc !== this.pc) return;
      const ice = iceOf(pc.localDescription.sdp);
      this.emit("note", `друг ищет новый путь, отвечаю (кандидатов ${ice.cands.length})`);
      this._signal("ice-answer", { id: m.id, ...ice });
    } else if (kind === "ice-answer") {
      if (this.role !== "offerer" || m.id !== this.restartId || pc.signalingState !== "have-local-offer") return;
      this.restartId = null;
      await pc.setRemoteDescription({ type: "answer", sdp: withIce(pc.currentRemoteDescription.sdp, m) });
      if (this.again) {
        this.again = false;
        this._renegotiate();
      }
    }
  }

  // ---------- конец ----------

  _lost(why) {
    const was = this.connected;
    this.close(true);
    if (was) this.emit("lost", why);
  }

  close(silent) {
    this._troubleEnd();
    this.restartId = null;
    this.remoteRestart = false;
    if (this.dc) { this.dc.onclose = null; try { this.dc.close(); } catch (e) { /* уже закрыт */ } }
    if (this.pc) { this.pc.onconnectionstatechange = null; try { this.pc.close(); } catch (e) { /* уже закрыт */ } }
    this.pc = this.dc = null;
    this.tx = {};
    this.mediaReady = false;
    this.pending = {};
    this.negotiating = this.again = false;
    this.role = null;
    this._setState("offline");
    if (!silent) this.emit("lost");
  }
}
