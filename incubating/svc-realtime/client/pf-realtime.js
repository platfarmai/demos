/**
 * pf-realtime.js — Zero-dependency ESM browser client SDK for PlatFarm `svc-realtime` (v0.2.0).
 *
 * Supports:
 *   1. Full-Duplex Native WebSocket (`/api/realtime/ws`)
 *      - Live topic mutation: `subscribe(topics)` / `unsubscribe(topics)`
 *      - Upstream HTTP RPC dispatch with Promise Ack: `rpc(event, data)` / `emitAck(event, data)`
 *      - Client-initiated tenant publish: `publish(topic, event, data)`
 *      - Automatic `Last-Event-ID` (`sinceId`) gapless replay on reconnect
 *      - Exponential backoff reconnect with jitter + application heartbeat
 *   2. Native EventSource SSE (`/api/realtime/stream`) + automatic WS->SSE fallback (`mode: "auto"` or `fallbackToSSE: true`)
 *      - Same-origin `pf_access` cookie (`withCredentials: true`)
 *      - Automatic browser `Last-Event-ID` + explicit `sinceId` replay
 */

function resolveHttpBase(baseURL) {
  const raw = String(baseURL || "").trim();
  if (!raw) return "";
  return raw.replace(/\/+$/, "");
}

function resolveWsUrl(baseURL, path, queryParams) {
  const normalizedPath = (path || "/api/realtime/ws").startsWith("/")
    ? path || "/api/realtime/ws"
    : `/${path}`;
  const rawBase = String(baseURL || "").trim();

  const loc = typeof window !== "undefined" && window.location
    ? window.location
    : { protocol: "http:", host: "localhost" };

  let wsProto = loc.protocol === "https:" ? "wss" : "ws";
  let hostPart = loc.host;

  if (rawBase && !rawBase.startsWith("/")) {
    try {
      const hasScheme = /^(https?|wss?):\/\//i.test(rawBase);
      const parsed = new URL(hasScheme ? rawBase : `${loc.protocol}//${rawBase}`);
      wsProto = parsed.protocol === "https:" || parsed.protocol === "wss:" ? "wss" : "ws";
      hostPart = parsed.host || loc.host;
    } catch {
      const stripped = rawBase.replace(/^(https?|wss?):\/\//i, "").replace(/\/.*$/, "");
      if (stripped) hostPart = stripped;
      if (/^(https|wss):/i.test(rawBase)) wsProto = "wss";
      else if (/^(http|ws):/i.test(rawBase)) wsProto = "ws";
    }
  }

  const qs = queryParams.toString();
  return `${wsProto}://${hostPart}${normalizedPath}${qs ? `?${qs}` : ""}`;
}

function parseTopicList(topics) {
  const list = Array.isArray(topics)
    ? topics.flatMap((t) => String(t || "").split(","))
    : String(topics || "").split(",");
  const cleaned = list.map((t) => t.trim()).filter(Boolean);
  return Array.from(new Set(cleaned));
}

function normalizeTopics(topics) {
  const cleaned = parseTopicList(topics);
  return cleaned.length > 0 ? cleaned.join(",") : "default";
}

function createEmitter() {
  const listeners = new Map(); // event -> Set<fn>
  const anyListeners = new Set();

  return {
    on(event, fn) {
      if (typeof fn !== "function") return;
      if (event === "*") {
        anyListeners.add(fn);
        return;
      }
      if (!listeners.has(event)) listeners.set(event, new Set());
      listeners.get(event).add(fn);
    },
    off(event, fn) {
      if (event === "*") {
        if (!fn) anyListeners.clear();
        else anyListeners.delete(fn);
        return;
      }
      if (!fn) {
        listeners.delete(event);
        return;
      }
      listeners.get(event)?.delete(fn);
    },
    eventNames() {
      return Array.from(listeners.keys());
    },
    emitLocal(event, payload, meta) {
      const set = listeners.get(event);
      if (set) {
        for (const fn of Array.from(set)) {
          try {
            fn(payload, meta);
          } catch (err) {
            console.error(`[pf-realtime] listener error for "${event}"`, err);
          }
        }
      }
      if (anyListeners.size > 0 && !event.startsWith("__")) {
        for (const fn of Array.from(anyListeners)) {
          try {
            fn(event, payload, meta);
          } catch (err) {
            console.error(`[pf-realtime] wildcard listener error for "${event}"`, err);
          }
        }
      }
    },
  };
}

/**
 * Create a full-duplex native WebSocket client for PlatFarm `svc-realtime` (`/api/realtime/ws`).
 *
 * @param {object} [options]
 * @param {string} [options.baseURL=""] Optional origin override (defaults to current page origin).
 * @param {string} [options.wsPath="/api/realtime/ws"] WebSocket endpoint path.
 * @param {string|string[]} [options.topics="default"] Initial comma-separated topics or array of topics.
 * @param {number|string} [options.sinceId=0] Initial last seen event ID for gapless replay.
 * @param {string} [options.token=""] Optional bearer/query token (same-origin cookie works automatically).
 * @param {boolean} [options.autoConnect=true] Open socket immediately.
 * @param {boolean} [options.reconnect=true] Auto-reconnect with exponential backoff.
 * @param {number} [options.reconnectBaseMs=1000] Initial reconnect delay in ms.
 * @param {number} [options.reconnectMaxMs=30000] Max reconnect delay in ms.
 * @param {number} [options.heartbeatMs=25000] Application-level JSON ping interval (0 disables).
 * @param {number} [options.ackTimeoutMs=15000] Default timeout for Promise/callback acks.
 */
export function createWebSocketClient(options = {}) {
  const emitter = createEmitter();
  const pendingAcks = new Map(); // ackId -> { resolve, reject, callback, timer }

  let ws = null;
  let ackSeq = 0;
  let lastEventId = Number(options.sinceId || 0) || 0;
  let state = "disconnected"; // disconnected | connecting | connected
  let manualClose = false;
  let reconnectAttempt = 0;
  let reconnectTimer = null;
  let heartbeatTimer = null;

  const reconnectEnabled = options.reconnect !== false;
  const reconnectBaseMs = Math.max(200, Number(options.reconnectBaseMs || 1000));
  const reconnectMaxMs = Math.max(reconnectBaseMs, Number(options.reconnectMaxMs || 30000));
  const heartbeatMs = options.heartbeatMs === undefined ? 25000 : Number(options.heartbeatMs);
  const defaultAckTimeoutMs = Math.max(500, Number(options.ackTimeoutMs || 15000));
  const topicSet = new Set(parseTopicList(options.topics || "default"));
  if (topicSet.size === 0) topicSet.add("default");

  function setState(next) {
    if (state === next) return;
    state = next;
    emitter.emitLocal("state", next, { mode: "ws" });
  }

  function clearHeartbeat() {
    if (heartbeatTimer) {
      clearInterval(heartbeatTimer);
      heartbeatTimer = null;
    }
  }

  function clearReconnect() {
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
  }

  function failPendingAcks(reason) {
    for (const [id, pending] of pendingAcks) {
      clearTimeout(pending.timer);
      pendingAcks.delete(id);
      if (pending.reject) {
        pending.reject(new Error(reason));
      } else if (pending.callback) {
        pending.callback({ ok: false, error: reason });
      }
    }
  }

  function buildUrl() {
    const q = new URLSearchParams();
    const currentTopics = Array.from(topicSet).join(",") || "default";
    q.set("topics", currentTopics);
    if (lastEventId > 0) q.set("sinceId", String(lastEventId));
    if (options.token) q.set("token", String(options.token));
    return resolveWsUrl(options.baseURL, options.wsPath || "/api/realtime/ws", q);
  }

  function scheduleReconnect() {
    if (!reconnectEnabled || manualClose) return;
    clearReconnect();
    const exp = Math.min(reconnectMaxMs, reconnectBaseMs * Math.pow(2, reconnectAttempt));
    const jitter = Math.floor(Math.random() * Math.min(1000, exp * 0.25));
    reconnectAttempt += 1;
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      if (!manualClose) connect();
    }, exp + jitter);
  }

  function sendFrameAck(frame, timeoutMs = defaultAckTimeoutMs, label = frame.op || frame.event || "frame") {
    return new Promise((resolve, reject) => {
      if (!ws || ws.readyState !== WebSocket.OPEN) {
        reject(new Error("WebSocket is not connected"));
        return;
      }
      const ackId = `pf_${++ackSeq}`;
      const wire = { ...frame, ackId };
      const timer = setTimeout(() => {
        pendingAcks.delete(ackId);
        reject(new Error(`Ack timeout after ${timeoutMs}ms for "${label}"`));
      }, timeoutMs);
      pendingAcks.set(ackId, { resolve, reject, timer });
      ws.send(JSON.stringify(wire));
    });
  }

  function connect() {
    if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
      return client;
    }
    manualClose = false;
    clearReconnect();
    setState("connecting");

    const socket = new WebSocket(buildUrl());
    ws = socket;

    socket.onopen = () => {
      reconnectAttempt = 0;
      setState("connected");
      if (heartbeatMs > 0) {
        clearHeartbeat();
        heartbeatTimer = setInterval(() => {
          if (ws && ws.readyState === WebSocket.OPEN) {
            ws.send(JSON.stringify({ op: "ping", data: { ts: Date.now() } }));
          }
        }, heartbeatMs);
      }
      emitter.emitLocal("connect", { mode: "ws", sinceId: lastEventId }, { mode: "ws" });
    };

    socket.onerror = (err) => {
      emitter.emitLocal("error", err, { mode: "ws" });
    };

    socket.onclose = (ev) => {
      if (ws === socket) ws = null;
      clearHeartbeat();
      failPendingAcks("WebSocket disconnected before ack received");
      setState("disconnected");
      const reason = manualClose ? "client disconnect" : ev.reason || `close:${ev.code}`;
      emitter.emitLocal("disconnect", { reason, code: ev.code, manual: manualClose }, { mode: "ws" });
      if (!manualClose) {
        scheduleReconnect();
      }
    };

    socket.onmessage = (ev) => {
      let frame;
      try {
        frame = JSON.parse(ev.data);
      } catch {
        emitter.emitLocal("message", ev.data, { mode: "ws", raw: ev.data });
        return;
      }

      // Track monotonic event ID for gapless ?sinceId= resume
      if (typeof frame.id === "number" && frame.id > lastEventId) {
        lastEventId = frame.id;
      }

      // Handle Ack replies (`event === "__ack"`)
      if (frame.event === "__ack" && frame.ackId) {
        const pending = pendingAcks.get(frame.ackId);
        if (pending) {
          clearTimeout(pending.timer);
          pendingAcks.delete(frame.ackId);
          if (pending.resolve) pending.resolve(frame.data);
          else if (pending.callback) pending.callback(frame.data);
        }
        return;
      }

      const evName = frame.event || "message";
      const payload = frame.data !== undefined ? frame.data : frame;
      emitter.emitLocal(evName, payload, frame);
      if (evName !== "message") {
        emitter.emitLocal("message", frame, frame);
      }
    };

    return client;
  }

  function disconnect(code = 1000, reason = "client disconnect") {
    manualClose = true;
    clearReconnect();
    clearHeartbeat();
    failPendingAcks("client disconnected");
    if (ws) {
      try {
        ws.close(code, reason);
      } catch {
        // ignore close errors
      }
      ws = null;
    }
    setState("disconnected");
    return client;
  }

  function subscribe(topics, timeoutMs = defaultAckTimeoutMs) {
    const list = parseTopicList(topics);
    for (const t of list) topicSet.add(t);
    return sendFrameAck({ op: "subscribe", topics: list }, timeoutMs, "subscribe");
  }

  function unsubscribe(topics, timeoutMs = defaultAckTimeoutMs) {
    const list = parseTopicList(topics);
    for (const t of list) topicSet.delete(t);
    return sendFrameAck({ op: "unsubscribe", topics: list }, timeoutMs, "unsubscribe");
  }

  function publish(topic, event, data = {}, timeoutMs = defaultAckTimeoutMs) {
    return sendFrameAck(
      { op: "publish", topic: String(topic || "default"), event: String(event || ""), data },
      timeoutMs,
      `publish:${event}`,
    );
  }

  function rpc(event, data = {}, timeoutMs = defaultAckTimeoutMs) {
    return sendFrameAck(
      { op: "rpc", event: String(event || ""), data },
      timeoutMs,
      `rpc:${event}`,
    );
  }

  function emit(event, data = {}, ackCb) {
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      if (typeof ackCb === "function") {
        ackCb({ ok: false, error: "WebSocket is not connected" });
      }
      return false;
    }
    const frame = { event, data };
    if (typeof ackCb === "function") {
      const ackId = `pf_${++ackSeq}`;
      frame.ackId = ackId;
      const timer = setTimeout(() => {
        pendingAcks.delete(ackId);
        ackCb({ ok: false, error: "Ack timeout" });
      }, defaultAckTimeoutMs);
      pendingAcks.set(ackId, { callback: ackCb, timer });
    }
    ws.send(JSON.stringify(frame));
    return true;
  }

  function emitAck(event, data = {}, timeoutMs = defaultAckTimeoutMs) {
    return rpc(event, data, timeoutMs);
  }

  const client = {
    mode: "ws",
    get state() {
      return state;
    },
    get connected() {
      return state === "connected";
    },
    getTopics() {
      return Array.from(topicSet);
    },
    getLastEventId() {
      return lastEventId;
    },
    setLastEventId(id) {
      const n = Number(id || 0);
      if (Number.isFinite(n) && n >= 0) lastEventId = n;
      return client;
    },
    connect,
    disconnect,
    subscribe,
    unsubscribe,
    publish,
    rpc,
    emit,
    emitAck,
    on(event, fn) {
      emitter.on(event, fn);
      return client;
    },
    once(event, fn) {
      const wrap = (payload, meta) => {
        emitter.off(event, wrap);
        fn(payload, meta);
      };
      emitter.on(event, wrap);
      return client;
    },
    off(event, fn) {
      emitter.off(event, fn);
      return client;
    },
    onAny(fn) {
      emitter.on("*", fn);
      return client;
    },
  };

  if (options.autoConnect !== false) {
    connect();
  }
  return client;
}

/**
 * Create a native EventSource SSE client for PlatFarm `svc-realtime` (`/api/realtime/stream`).
 * Automatically resumes with `Last-Event-ID` / `?sinceId=` and supports dynamic event subscriptions.
 */
export function createSSEClient(options = {}) {
  const emitter = createEmitter();
  const boundSourceEvents = new Set();

  let es = null;
  let state = "disconnected";
  let lastEventId = Number(options.sinceId || 0) || 0;

  const base = resolveHttpBase(options.baseURL);
  const ssePath = (options.ssePath || "/api/realtime/stream").startsWith("/")
    ? options.ssePath || "/api/realtime/stream"
    : `/${options.ssePath}`;
  const topicSet = new Set(parseTopicList(options.topics || "default"));
  if (topicSet.size === 0) topicSet.add("default");
  const withCredentials = options.withCredentials !== false;
  const mux = Boolean(options.mux);

  function setState(next) {
    if (state === next) return;
    state = next;
    emitter.emitLocal("state", next, { mode: "sse" });
  }

  function handleSSEMessage(rawEv) {
    let parsed = null;
    try {
      parsed = JSON.parse(rawEv.data);
    } catch {
      parsed = { event: rawEv.type || "message", data: rawEv.data };
    }
    const idNum = Number(parsed?.id || rawEv.lastEventId || 0);
    if (Number.isFinite(idNum) && idNum > lastEventId) {
      lastEventId = idNum;
    }
    const evName = parsed?.event || rawEv.type || "message";
    const payload = parsed?.data !== undefined ? parsed.data : parsed;
    emitter.emitLocal(evName, payload, parsed);
    if (evName !== "message") {
      emitter.emitLocal("message", parsed, parsed);
    }
  }

  function bindEventOnSource(eventName) {
    const clean = String(eventName || "").trim();
    if (!es || !clean || clean === "connect" || clean === "disconnect" || clean === "error" || clean === "state" || clean === "*") {
      return;
    }
    if (boundSourceEvents.has(clean)) return;
    boundSourceEvents.add(clean);
    es.addEventListener(clean, handleSSEMessage);
  }

  function buildUrl() {
    const q = new URLSearchParams();
    q.set("topics", Array.from(topicSet).join(",") || "default");
    if (lastEventId > 0) q.set("sinceId", String(lastEventId));
    if (mux) q.set("mux", "1");
    if (options.token) q.set("token", String(options.token));
    return `${base}${ssePath}?${q.toString()}`;
  }

  function connect() {
    disconnect();
    setState("connecting");
    boundSourceEvents.clear();

    const source = new EventSource(buildUrl(), { withCredentials });
    es = source;

    source.onopen = () => {
      setState("connected");
      emitter.emitLocal("connect", { mode: "sse", sinceId: lastEventId }, { mode: "sse" });
    };

    source.onerror = (err) => {
      if (source.readyState === EventSource.CLOSED) {
        setState("disconnected");
        emitter.emitLocal("disconnect", { reason: "sse closed", manual: false }, { mode: "sse" });
      } else {
        setState("connecting");
      }
      emitter.emitLocal("error", err, { mode: "sse" });
    };

    bindEventOnSource("message");
    if (Array.isArray(options.events)) {
      for (const ev of options.events) bindEventOnSource(ev);
    }
    for (const ev of emitter.eventNames()) {
      bindEventOnSource(ev);
    }

    return client;
  }

  function disconnect() {
    if (es) {
      es.close();
      es = null;
    }
    boundSourceEvents.clear();
    setState("disconnected");
    return client;
  }

  async function subscribe(topics) {
    for (const t of parseTopicList(topics)) topicSet.add(t);
    if (es) connect();
    return { ok: true, topics: Array.from(topicSet) };
  }

  async function unsubscribe(topics) {
    for (const t of parseTopicList(topics)) topicSet.delete(t);
    if (es) connect();
    return { ok: true, topics: Array.from(topicSet) };
  }

  async function publish(topic, event, data = {}) {
    const headers = { "Content-Type": "application/json" };
    if (options.token) headers.Authorization = `Bearer ${options.token}`;
    const res = await fetch(`${base}/api/realtime/publish`, {
      method: "POST",
      credentials: withCredentials ? "include" : "same-origin",
      headers,
      body: JSON.stringify({ topic: String(topic || "default"), event: String(event || ""), data }),
    });
    const body = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(body?.error || `HTTP ${res.status}`);
    return body;
  }

  async function rpc() {
    throw new Error("rpc() requires WebSocket mode (SSE is server->client only)");
  }

  const client = {
    mode: "sse",
    get state() {
      return state;
    },
    get connected() {
      return state === "connected";
    },
    getTopics() {
      return Array.from(topicSet);
    },
    getLastEventId() {
      return lastEventId;
    },
    setLastEventId(id) {
      const n = Number(id || 0);
      if (Number.isFinite(n) && n >= 0) lastEventId = n;
      return client;
    },
    connect,
    disconnect,
    subscribe,
    unsubscribe,
    publish,
    rpc,
    on(event, fn) {
      emitter.on(event, fn);
      bindEventOnSource(event);
      return client;
    },
    once(event, fn) {
      const wrap = (payload, meta) => {
        emitter.off(event, wrap);
        fn(payload, meta);
      };
      emitter.on(event, wrap);
      bindEventOnSource(event);
      return client;
    },
    off(event, fn) {
      emitter.off(event, fn);
      return client;
    },
    onAny(fn) {
      emitter.on("*", fn);
      return client;
    },
  };

  if (options.autoConnect !== false) {
    connect();
  }
  return client;
}

/**
 * Create an auto-degrading client that connects via WebSocket first and falls back to SSE
 * if WebSocket fails before establishing a connection.
 */
function createAutoFallbackClient(options = {}) {
  const maxWsFailures = Math.max(1, Number(options.maxWsFailures || 2));
  const registeredListeners = []; // { event, fn }
  const registeredAny = [];
  let wsEverConnected = false;
  let wsFailures = 0;

  let active = createWebSocketClient({ ...options, autoConnect: false });

  function attachListeners(target) {
    for (const item of registeredListeners) target.on(item.event, item.fn);
    for (const fn of registeredAny) target.onAny(fn);
  }

  function switchToSSE() {
    if (active.mode === "sse") return;
    const sinceId = active.getLastEventId();
    const topics = active.getTopics();
    active.disconnect();
    active = createSSEClient({
      ...options,
      topics,
      sinceId,
      mux: options.mux !== false,
      autoConnect: false,
    });
    attachListeners(active);
    active.connect();
  }

  active.on("connect", () => {
    wsEverConnected = true;
    wsFailures = 0;
  });

  active.on("disconnect", (info) => {
    if (!wsEverConnected && !info?.manual) {
      wsFailures += 1;
      if (wsFailures >= maxWsFailures) {
        switchToSSE();
      }
    }
  });

  const proxy = {
    get mode() {
      return active.mode;
    },
    get state() {
      return active.state;
    },
    get connected() {
      return active.connected;
    },
    getTopics() {
      return active.getTopics();
    },
    getLastEventId() {
      return active.getLastEventId();
    },
    setLastEventId(id) {
      active.setLastEventId(id);
      return proxy;
    },
    connect() {
      active.connect();
      return proxy;
    },
    disconnect(code, reason) {
      active.disconnect(code, reason);
      return proxy;
    },
    subscribe(topics, timeoutMs) {
      return active.subscribe(topics, timeoutMs);
    },
    unsubscribe(topics, timeoutMs) {
      return active.unsubscribe(topics, timeoutMs);
    },
    publish(topic, event, data, timeoutMs) {
      return active.publish(topic, event, data, timeoutMs);
    },
    rpc(event, data, timeoutMs) {
      return active.rpc(event, data, timeoutMs);
    },
    emit(event, data, ackCb) {
      if (typeof active.emit === "function") return active.emit(event, data, ackCb);
      return false;
    },
    emitAck(event, data, timeoutMs) {
      return active.rpc(event, data, timeoutMs);
    },
    on(event, fn) {
      registeredListeners.push({ event, fn });
      active.on(event, fn);
      return proxy;
    },
    once(event, fn) {
      const wrap = (payload, meta) => {
        proxy.off(event, wrap);
        fn(payload, meta);
      };
      return proxy.on(event, wrap);
    },
    off(event, fn) {
      for (let i = registeredListeners.length - 1; i >= 0; i--) {
        if (registeredListeners[i].event === event && (!fn || registeredListeners[i].fn === fn)) {
          registeredListeners.splice(i, 1);
        }
      }
      active.off(event, fn);
      return proxy;
    },
    onAny(fn) {
      registeredAny.push(fn);
      active.onAny(fn);
      return proxy;
    },
  };

  if (options.autoConnect !== false) {
    proxy.connect();
  }
  return proxy;
}

/**
 * Unified factory for PlatFarm `svc-realtime` browser clients.
 * Set `mode: "ws"` (default), `mode: "sse"`, or `mode: "auto"` / `fallbackToSSE: true`.
 */
export function createRealtimeClient(options = {}) {
  const mode = String(options.mode || (options.fallbackToSSE ? "auto" : "ws")).toLowerCase();
  if (mode === "sse") {
    return createSSEClient(options);
  }
  if (mode === "auto" || options.fallbackToSSE) {
    return createAutoFallbackClient(options);
  }
  return createWebSocketClient(options);
}

export default createRealtimeClient;
