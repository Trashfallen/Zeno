// Звук системы от программы (WASAPI без звука Zeno) в звуковую дорожку
// трансляции. Куски float32 (L R подряд, 48 кГц) приходят из страницы через
// port. Небольшой запас сглаживает неровную доставку; если запас разросся
// (страница подвисала), лишнее выбрасывается - задержка не копится.

const RATE = 48000;
const CAP = RATE * 2; // 1 с стерео
const START = Math.round(RATE * 0.03); // набрать 30 мс перед стартом
const MAX = Math.round(RATE * 0.15); // больше 150 мс в запасе - сбросить до START

class SysAudio extends AudioWorkletProcessor {
  constructor() {
    super();
    this.buf = new Float32Array(CAP);
    this.r = 0; // в сэмплах (не кадрах)
    this.w = 0;
    this.n = 0; // кадров в запасе
    this.playing = false;
    this.port.onmessage = (e) => this.push(e.data);
  }

  push(x) {
    for (let i = 0; i < x.length; i++) {
      this.buf[this.w] = x[i];
      this.w = (this.w + 1) % CAP;
    }
    this.n = Math.min(this.n + x.length / 2, CAP / 2);
    if (this.n > MAX) {
      const drop = this.n - START;
      this.r = (this.r + drop * 2) % CAP;
      this.n = START;
    }
  }

  process(_in, outputs) {
    const out = outputs[0];
    const L = out[0];
    const R = out[1] || out[0];
    const len = L.length;
    if (!this.playing && this.n >= START) this.playing = true;
    if (!this.playing || this.n < len) {
      // пусто: тишина и снова набираем запас
      this.playing = false;
      L.fill(0);
      if (R !== L) R.fill(0);
      return true;
    }
    for (let i = 0; i < len; i++) {
      L[i] = this.buf[this.r];
      R[i] = this.buf[this.r + 1];
      this.r = (this.r + 2) % CAP;
    }
    this.n -= len;
    return true;
  }
}

registerProcessor("sysaudio", SysAudio);
