"use strict";

(() => {
  const $ = (id) => document.getElementById(id);
  const ui = Object.fromEntries(Array.from(document.querySelectorAll("[id]"), (node) => [node.id, node]));
  let code = "";
  let session = null;
  let state = null;
  let selection = null; // A tank ID follows that tank as it moves; cells retain coordinates.
  let pendingOrder = null; // Retained verbatim until a definitive server response.
  let busy = false;
  let fetching = false;
  let generation = 0;
  let pollTimer;
  let boundaryAt = null;
  let remainingAt = null;
  let snapshotAt = 0;
  let snapshotMonotonic = 0;
  let synchronized = false;
  let juryOptions = "";
  let jurySelection = "";
  let juryRows = "";
  let boardDimension = 0;
  const cells = new Map();
  const eventSignatures = new Map();
  const rosterSignatures = new Map();

  class APIError extends Error {
    constructor(message, status, definitive = true) {
      super(message);
      this.status = status;
      this.definitive = definitive;
    }
  }

  async function api(path, payload) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 12000);
    try {
      const response = await fetch(path, {
        method: payload === undefined ? "GET" : "POST",
        credentials: "same-origin",
        cache: "no-store",
        headers: payload === undefined ? { Accept: "application/json" } : { Accept: "application/json", "Content-Type": "application/json", "X-Tank-Tactics": "1" },
        body: payload === undefined ? undefined : JSON.stringify(payload),
        signal: controller.signal,
      });
      if (response.status === 204 && response.ok) return { ok: true };
      let data;
      try { data = await response.json(); }
      catch { throw new APIError(`Server returned an unreadable response (${response.status}).`, response.status, false); }
      if (!response.ok) {
        // A 5xx may have happened after committing an order: retain its idempotency key.
        throw new APIError(typeof data?.error === "string" ? data.error : `Request failed (${response.status}).`, response.status, response.status < 500);
      }
      if (!data || typeof data !== "object") throw new APIError("Invalid server response.", response.status, false);
      return data;
    } catch (error) {
      if (error instanceof APIError) throw error;
      throw new APIError(error.name === "AbortError" ? "Request timed out. The server may still have received it." : "Network unavailable. Check your connection.", 0, false);
    } finally { clearTimeout(timeout); }
  }

  function notice(text, error = false) {
    ui.notice.textContent = text;
    ui.notice.classList.toggle("error", error);
    ui.notice.hidden = !text;
  }

  function connection(text, kind) {
    $("connection-label").textContent = text;
    $("connection-dot").className = `signal ${kind}`;
  }

  function phase() {
    const status = String(state?.status || "").toLowerCase();
    if (["lobby", "waiting", "pending"].includes(status)) return "lobby";
    if (["active", "running", "started", "playing"].includes(status)) return "active";
    if (status === "paused") return "paused";
    if (["finished", "ended", "completed", "complete"].includes(status)) return "finished";
    if (["cancelled", "canceled"].includes(status)) return "cancelled";
    return "unknown";
  }

  function apValue() {
    const value = state?.you?.ap;
    if (typeof value !== "string" || !/^\d+$/.test(value)) return 0n;
    try { return BigInt(value); } catch { return 0n; }
  }

  function players() { return Array.isArray(state?.players) ? state.players : []; }
  function distance(a, b) { return Math.abs(a.x - b.x) + Math.abs(a.y - b.y); }
  function validPoint(point) { return point && Number.isInteger(point.x) && Number.isInteger(point.y); }
  function target() { return selection?.type === "tank" ? players().find((p) => p.id === selection.id) : null; }
  function ownPlayer() { return state?.you; }
  function actionable() { return synchronized && !busy && !pendingOrder && phase() === "active" && ownPlayer()?.alive === true; }
  function isHost() { return !!state?.you && state.you.id === state.hostId; }
  function canVote() { return synchronized && !busy && !pendingOrder && phase() === "active" && !!state?.jury; }

  function setBusy(value) {
    busy = value;
    for (const form of document.querySelectorAll("form")) form.querySelector("button[type=submit]").disabled = value || !!pendingOrder;
    $("logout-button").disabled = value || !!pendingOrder;
    $("back-button").disabled = value || !!pendingOrder;
    $("retry-button").disabled = value;
    renderControls();
  }

  function renderControls() {
    const you = ownPlayer();
    const selected = target();
    const canAct = actionable();
    const ap = apValue();
    const occupied = selection?.type === "cell" && players().some((p) => p.alive && p.x === selection.x && p.y === selection.y);
    const adjacent = you && validPoint(you) && selection?.type === "cell" && distance(you, selection) === 1;
    const other = selected?.alive === true && selected.id !== you?.id && validPoint(selected) && validPoint(you);
    const inRange = other && Number.isFinite(you.range) && distance(you, selected) <= you.range;
    $("move-button").disabled = !(canAct && ap >= 1n && adjacent && !occupied);
    $("shoot-button").disabled = !(canAct && ap >= 1n && inRange);
    $("transfer-button").disabled = !(canAct && ap >= 1n && inRange);
    $("upgrade-button").disabled = !(canAct && ap >= 2n && you.range < 5);
    $("resign-button").disabled = !canAct;
    $("private-stats").hidden = !you;
    $("private-activity").hidden = !you;
    $("identity-label").textContent = you ? [you.name, you.alive ? "" : "Eliminated", isHost() ? "Host" : ""].filter(Boolean).join(" · ") : "Spectator";
    $("you-ap").textContent = you ? String(you.ap ?? "—") : "—";
    $("you-health").textContent = you ? String(you.health ?? "—") : "—";
    $("you-range").textContent = you ? `${you.range} / 5` : "—";
    let hint = "Select an empty neighbor to move, or a tank within your range to shoot or transfer AP.";
    if (!you) hint = "Spectators cannot take actions.";
    else if (pendingOrder) hint = "Retry the pending action before submitting another.";
    else if (!you.alive) hint = state.jury ? "You are eliminated. You can participate in the jury below." : "You are eliminated.";
    else if (!synchronized) hint = "Actions are disabled until the match state updates.";
    else if (phase() === "lobby") hint = "Waiting for the host to start the match.";
    else if (phase() === "paused") hint = "Actions are disabled while paused.";
    else if (phase() !== "active") hint = "This match is not accepting actions.";
    else if (state.preparing) hint = `Preparation: negotiate now. First AP at ${state.rollover} UTC.`;
    else if (ap < 1n) hint = "No AP available.";
    $("action-hint").textContent = hint;
    const lobby = phase() === "lobby";
    const host = isHost();
    const canManage = !busy && !pendingOrder && synchronized;
    $("manage-panel").hidden = !you || !(host || lobby);
    $("manage-title").textContent = host ? "Host controls" : "Lobby controls";
    $("manage-hint").hidden = !lobby;
    $("manage-hint").textContent = host ? "Share the code to invite players. At least two players are needed to start." : "The host will choose the board size and daily income time at start.";
    const startForm = $("start-form");
    if (host && lobby && startForm.hidden) {
      // Initialize only on entry, not on every polling response.
      $("board-side").value = state.boardSize;
      $("rollover").value = state.rollover;
    }
    startForm.hidden = !(host && lobby);
    $("board-side").min = Math.max(5, Math.ceil(Math.sqrt(players().length)));
    $("board-side").disabled = $("rollover").disabled = busy;
    $("start-button").disabled = !(canManage && players().length >= 2);
    $("pause-button").hidden = !(host && phase() === "active");
    $("resume-button").hidden = !(host && phase() === "paused");
    $("skip-day-button").hidden = !state?.canSkipDay;
    $("skip-day-button").disabled = !canManage || !state?.canSkipDay;
    $("cancel-button").hidden = !(host && ["lobby", "active", "paused"].includes(phase()));
    $("leave-button").hidden = !(you && lobby);
    for (const kind of ["pause", "resume", "cancel", "leave"]) $(`${kind}-button`).disabled = !canManage;
    $("logout-button").hidden = !session && !you;
    $("retry-panel").hidden = !pendingOrder;
    renderJury();
    if (selected) $("selection-text").textContent = `Target: ${selected.name} · (${selected.x}, ${selected.y})${selected.alive ? "" : " · Eliminated"}`;
    else if (selection?.type === "tank") $("selection-text").textContent = "Selected tank is no longer in the match";
    else if (selection) $("selection-text").textContent = `Selected cell: (${selection.x}, ${selection.y})`;
    else $("selection-text").textContent = "No target selected";
  }

  function renderJury() {
    const ballot = state?.jury;
    const select = $("jury-target");
    $("jury-panel").hidden = !ballot;
    if (!ballot) {
      if (juryRows) $("jury-votes").replaceChildren();
      if (juryOptions) select.replaceChildren();
      juryRows = juryOptions = jurySelection = "";
      return;
    }
    const byID = new Map(players().map((p) => [p.id, p]));
    const options = players().filter((p) => p.alive).map((p) => [p.id, p.name]);
    const ownVote = ballot.votes.find((v) => v.jurorId === ownPlayer()?.id)?.targetId || "";
    const rowData = ballot.votes.map(({ jurorId, targetId }) => {
      const juror = byID.get(jurorId);
      const selected = byID.get(targetId);
      return [juror?.name || "Juror", selected ? `${selected.name}${selected.alive ? "" : " (eliminated)"}` : "No selection"];
    });
    const rowsKey = JSON.stringify(rowData);
    if (juryRows !== rowsKey) {
      juryRows = rowsKey;
      $("jury-votes").replaceChildren(...rowData.map(([name, detail]) => {
        const row = document.createElement("li");
        row.textContent = `${name}: ${detail}`;
        return row;
      }));
    }
    const optionsKey = JSON.stringify(options);
    if (juryOptions !== optionsKey) {
      juryOptions = optionsKey;
      const draft = select.value;
      select.replaceChildren(new Option("Choose a tank", ""), ...options.map(([id, name]) => new Option(name, id)));
      select.value = byID.get(draft)?.alive ? draft : "";
    }
    const selectionKey = JSON.stringify([ballot.day, ownVote]);
    if (jurySelection !== selectionKey) {
      jurySelection = selectionKey;
      select.value = byID.get(ownVote)?.alive ? ownVote : "";
    }
    $("jury-status").textContent = `Opened on day ${ballot.day}. ${phase() === "paused" ? "Voting is on hold; selections are kept." : "Each living tank earns 1 bonus AP per three votes at the next active rollover."}`;
    select.disabled = !canVote();
    $("vote-button").disabled = !canVote() || !select.value || select.value === ownVote;
    $("withdraw-button").disabled = !canVote() || !ownVote;
  }

  function renderBoard() {
    const size = state?.size;
    // Guard against malformed responses allocating an unbounded board.
    const validSize = Number.isInteger(size) && size > 0 && size <= 100;
    $("board-empty").hidden = validSize;
    $("board").hidden = !validSize;
    $("board-size").textContent = validSize ? `${size} × ${size}` : "—";
    if (!validSize) { $("board-empty").textContent = "The board is not available yet."; return; }
    const board = $("board");
    if (boardDimension !== size) {
      const fragment = document.createDocumentFragment();
      cells.clear();
      board.style.setProperty("--size", String(size));
      for (let y = 0; y < size; y++) {
        for (let x = 0; x < size; x++) {
          const button = document.createElement("button");
          button.type = "button";
          button.tabIndex = -1;
          button.dataset.cell = `${x},${y}`;
          const glyph = document.createElement("span");
          glyph.className = "tank-glyph";
          glyph.setAttribute("aria-hidden", "true");
          const coord = document.createElement("span");
          coord.className = "cell-coord";
          coord.setAttribute("aria-hidden", "true");
          coord.textContent = `${x},${y}`;
          button.append(glyph, coord);
          cells.set(`${x},${y}`, { button, glyph, coord, x, y });
          fragment.append(button);
        }
      }
      board.replaceChildren(fragment);
      boardDimension = size;
    }
    const occupied = new Map(players().filter((p) => p.alive && validPoint(p)).map((p) => [`${p.x},${p.y}`, p]));
    const you = ownPlayer();
    for (const [key, cell] of cells) {
      const tank = occupied.get(key);
      const own = tank && tank.id === you?.id;
      const dist = validPoint(you) ? distance(you, cell) : Infinity;
      const selected = selection?.type === "tank" ? tank?.id === selection.id : selection?.x === cell.x && selection?.y === cell.y;
      const range = you?.alive && Number.isFinite(you.range) && dist > 0 && dist <= you.range;
      const move = you?.alive && dist === 1 && !tank;
      const className = ["cell", range ? "in-range" : "", move ? "can-move" : "", tank ? "occupied" : "", own ? "is-you" : "", selected ? "selected" : ""].filter(Boolean).join(" ");
      if (cell.button.className !== className) cell.button.className = className;
      cell.button.setAttribute("aria-pressed", String(!!selected));
      const label = `Cell ${cell.x}, ${cell.y}${tank ? `: ${tank.name}${own ? ", you" : ""}` : ": empty"}${move ? ", adjacent move destination" : ""}${range ? ", in firing range" : ""}`;
      if (cell.button.getAttribute("aria-label") !== label) cell.button.setAttribute("aria-label", label);
      cell.button.title = label;
      const glyph = tank ? "▰" : "";
      if (cell.glyph.textContent !== glyph) cell.glyph.textContent = glyph;
      const detail = own ? "You" : tank ? Array.from(tank.name).slice(0, 3).join("") : `${cell.x},${cell.y}`;
      if (cell.coord.textContent !== detail) cell.coord.textContent = detail;
    }
  }

  function renderRoster() {
    const all = players();
    $("roster-count").textContent = String(all.length);
    $("alive-count").textContent = `${all.filter((p) => p.alive).length} / ${all.length}`;
    for (const [id, alive] of [["roster", true], ["eliminated-roster", false]]) {
      const list = all.filter((p) => !!p.alive === alive);
      const signature = JSON.stringify([state.size, ...list.map((p) => [p.id, p.name, p.x, p.y, p.id === state.hostId, p.id === state.you?.id])]);
      if (rosterSignatures.get(id) === signature) continue;
      rosterSignatures.set(id, signature);
      const fragment = document.createDocumentFragment();
      for (const player of list) {
        const row = document.createElement("li");
        const info = document.createElement("div");
        const name = document.createElement("span");
        name.className = "roster-name";
        name.textContent = player.name;
        const detail = document.createElement("span");
        detail.className = "roster-detail";
        detail.textContent = state.size > 0 ? (alive ? `Position ${player.x}, ${player.y}` : "Eliminated") : "";
        info.append(name, detail);
        const badge = document.createElement("span");
        badge.className = "roster-badge";
        badge.textContent = [player.id === state.you?.id ? "YOU" : "", player.id === state.hostId ? "HOST" : ""].filter(Boolean).join(" / ");
        row.append(info, badge);
        fragment.append(row);
      }
      $(id).replaceChildren(fragment);
    }
    $("eliminated-title").hidden = !all.some((p) => !p.alive);
  }

  function renderEvents(id, events, emptyId) {
    const list = Array.isArray(events) ? events.slice(-100).reverse() : [];
    $(emptyId).hidden = list.length > 0;
    const signature = JSON.stringify(list.map((event) => [event.id, event.text, event.time]));
    if (eventSignatures.get(id) === signature) return;
    eventSignatures.set(id, signature);
    const container = $(id);
    const oldScroll = container.scrollTop;
    const fragment = document.createDocumentFragment();
    for (const event of list) {
      const row = document.createElement("li");
      const time = document.createElement("time");
      const date = new Date(event.time);
      const valid = Number.isFinite(date.getTime());
      time.textContent = valid ? date.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "—";
      if (valid) { time.dateTime = date.toISOString(); time.title = date.toLocaleString(); }
      const text = document.createElement("p");
      text.textContent = event.text;
      row.append(time, text);
      fragment.append(row);
    }
    container.replaceChildren(fragment);
    container.scrollTop = oldScroll;
  }

  function renderCountdown() {
    if (!state) return;
    const paused = phase() === "paused";
    if (!paused && phase() !== "active") { $("countdown").textContent = "—"; return; }
    // Prefer server-relative time; a skewed client clock must not shift payday.
    const seconds = remainingAt !== null ? Math.max(0, Math.ceil(remainingAt - (performance.now() - snapshotMonotonic) / 1000)) : boundaryAt !== null ? Math.max(0, Math.ceil((boundaryAt - Date.now()) / 1000)) : null;
    if (seconds === null) { $("countdown").textContent = "Awaiting timer"; return; }
    const hours = Math.floor(seconds / 3600);
    const minutes = Math.floor((seconds % 3600) / 60);
    const tail = String(seconds % 60).padStart(2, "0");
    $("countdown").textContent = seconds === 0 ? "Boundary due" : hours ? `${hours}h ${String(minutes).padStart(2, "0")}m ${tail}s` : `${minutes}m ${tail}s`;
    if (paused) $("countdown").textContent += " · skipped if paused";
    $("countdown").title = boundaryAt !== null ? new Date(boundaryAt).toLocaleString() : "Based on the latest server snapshot";
  }

  function renderState() {
    $("match-title").textContent = state.name || "Unnamed match";
    $("match-status").textContent = state.preparing && phase() === "active" ? "Preparation" : state.status || "Unknown";
    $("match-day").textContent = String(state.day ?? "—");
    $("match-code").textContent = code;
    const ended = ["finished", "cancelled"].includes(phase()) || !!state.winnerId;
    $("outcome").hidden = !ended;
    const winner = players().find((p) => p.id === state.winnerId);
    $("outcome").textContent = state.winnerId ? (winner ? `${winner.name} wins.` : "Match finished.") : phase() === "cancelled" ? "Match cancelled." : "Match finished.";
    renderBoard();
    renderRoster();
    renderControls();
    renderEvents("public-events", state.publicEvents, "public-empty");
    renderEvents("private-events", state.you ? state.privateEvents : [], "private-empty");
    renderCountdown();
  }

  async function refresh() {
    if (!code || fetching) return;
    const requestedCode = code;
    const requestedGeneration = generation;
    fetching = true;
    try {
      const data = await api(`/api/state?code=${encodeURIComponent(requestedCode)}`);
      if (requestedGeneration !== generation) return;
      if (!Array.isArray(data.players) || typeof data.status !== "string") throw new APIError("Incomplete match data.", 200, false);
      state = data;
      synchronized = true;
      snapshotAt = Date.now();
      snapshotMonotonic = performance.now();
      const boundary = typeof data.nextBoundary === "string" ? Date.parse(data.nextBoundary) : NaN;
      boundaryAt = Number.isFinite(boundary) ? boundary : null;
      remainingAt = typeof data.remainingSeconds === "number" && Number.isFinite(data.remainingSeconds) ? Math.max(0, data.remainingSeconds) : null;
      if (data.you) session = { code: requestedCode, playerId: data.you.id };
      connection("Connected", "online");
      $("last-updated").textContent = `Updated ${new Date(snapshotAt).toLocaleTimeString()}`;
      renderState();
    } catch (error) {
      if (requestedGeneration !== generation) return;
      synchronized = false;
      connection("Connection interrupted", "offline");
      $("last-updated").textContent = `${error.message} Retrying every 3 seconds.`;
      $("board-empty").textContent = "Could not load the board. Retrying automatically.";
      renderControls();
    } finally { fetching = false; }
  }

  function schedulePoll() {
    clearInterval(pollTimer);
    // Fixed cadence; refresh skips overlapping requests rather than stacking them.
    pollTimer = setInterval(refresh, 3000);
  }

  async function enterMatch(nextCode) {
    clearInterval(pollTimer);
    generation++;
    code = String(nextCode).trim();
    state = null;
    selection = null;
    synchronized = false;
    boundaryAt = remainingAt = null;
    boardDimension = 0;
    cells.clear();
    eventSignatures.clear();
    rosterSignatures.clear();
    $("board").replaceChildren();
    $("board").hidden = true;
    $("board-empty").hidden = false;
    $("board-empty").textContent = "Loading board…";
    $("match-code").textContent = code;
    $("match-title").textContent = "Loading match…";
    $("match-status").textContent = "—";
    $("match-day").textContent = "—";
    $("countdown").textContent = "—";
    $("alive-count").textContent = "—";
    $("board-size").textContent = "—";
    $("roster-count").textContent = "0";
    $("last-updated").textContent = "Connecting…";
    for (const id of ["roster", "eliminated-roster", "public-events", "private-events"]) $(id).replaceChildren();
    $("eliminated-title").hidden = true;
    $("public-empty").hidden = false;
    $("outcome").hidden = true;
    $("entry-view").hidden = true;
    $("game-view").hidden = false;
    connection("Connecting", "");
    renderControls();
    await refresh();
    schedulePoll();
  }

  function returnToEntry() {
    generation++;
    clearInterval(pollTimer);
    code = "";
    state = null;
    selection = null;
    synchronized = false;
    $("entry-view").hidden = false;
    $("game-view").hidden = true;
    connection(session ? "Signed in" : "Not signed in", "online");
    $("create-name").focus();
  }

  function showToken(token) {
    $("recovery-token").value = typeof token === "string" ? token : "";
    $("token-panel").hidden = !token;
    if (!token) notice("Session established, but no recovery token was supplied. Do not log out or clear your cookie unless you already saved a token.", true);
  }

  for (const kind of ["create", "join", "recover"]) {
    $(`${kind}-form`).addEventListener("submit", async (event) => {
      event.preventDefault();
      if (busy || pendingOrder) return;
      const form = event.currentTarget;
      const values = Object.fromEntries(new FormData(form));
      for (const key of Object.keys(values)) values[key] = values[key].trim();
      if (Object.values(values).some((value) => !value)) { notice("Please complete every field with a non-empty value.", true); return; }
      if (session && kind !== "recover") { notice("You are already signed in to a match. Reload to return to it, or log out before joining another.", true); return; }
      setBusy(true);
      notice("");
      try {
        const data = await api(`/api/${kind}`, values);
        // Surface the one-time token before a fallback session request can fail.
        if (kind !== "recover") showToken(data.recoveryToken);
        let identity = data;
        if (!identity.code || !identity.playerId) identity = await api("/api/session");
        if (!identity.code || !identity.playerId) throw new APIError("Session response did not include a match and player identity.", 200, false);
        session = { code: identity.code, playerId: identity.playerId };
        if (kind === "recover") { $("recover-token").value = ""; notice("Session recovered."); }
        await enterMatch(identity.code);
      } catch (error) { notice(error.message, true); }
      finally { setBusy(false); }
    });
  }

  $("spectate-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    if (busy || pendingOrder) return;
    const value = $("spectate-code").value.trim();
    if (!value) { notice("Enter a match code.", true); return; }
    notice("");
    setBusy(true);
    await enterMatch(value);
    setBusy(false);
  });

  $("board").addEventListener("click", (event) => {
    const button = event.target.closest("button[data-cell]");
    // Keyboard activation synthesizes a click with no pointer click count.
    if (!button || !state || event.detail === 0) return;
    const [x, y] = button.dataset.cell.split(",").map(Number);
    const tank = players().find((p) => p.alive && p.x === x && p.y === y);
    selection = tank ? { type: "tank", id: tank.id } : { type: "cell", x, y };
    renderBoard();
    renderControls();
  });

  async function sendOrder() {
    if (!pendingOrder || busy) return;
    const order = pendingOrder;
    setBusy(true);
    $("retry-panel").hidden = true;
    try {
      const data = await api("/api/action", order);
      if (typeof data.ok !== "boolean") throw new APIError("Order response is incomplete; its result is uncertain.", 200, false);
      pendingOrder = null;
      notice(typeof data.message === "string" ? data.message : data.ok ? "Order confirmed." : "Order rejected.", !data.ok);
      await refresh();
    } catch (error) {
      if (error.definitive) {
        pendingOrder = null;
        notice(error.message, true);
        await refresh();
      } else {
        $("retry-message").textContent = `${error.message} This ${order.kind} order may already have been applied. Retry to retrieve its result safely.`;
        notice("Action result uncertain. Use “Retry same action”.", true);
      }
    } finally { setBusy(false); }
  }

  for (const kind of ["move", "shoot", "transfer", "upgrade", "resign"]) {
    $(`${kind}-button`).addEventListener("click", () => {
      if ($(`${kind}-button`).disabled || !actionable()) return;
      if (kind === "resign" && !confirm("Resign? Your tank will be eliminated. This cannot be undone.")) return;
      if (!globalThis.crypto?.randomUUID) { notice("Orders require a secure browser context (HTTPS or localhost) with crypto.randomUUID support.", true); return; }
      const payload = { code, id: crypto.randomUUID(), kind };
      if (kind === "move") { payload.x = selection.x; payload.y = selection.y; }
      if (kind === "shoot" || kind === "transfer") payload.targetId = target().id;
      pendingOrder = Object.freeze(payload);
      sendOrder();
    });
  }
  $("retry-button").addEventListener("click", sendOrder);
  $("jury-target").addEventListener("change", renderJury);
  for (const [button, withdraw] of [["vote-button", false], ["withdraw-button", true]]) {
    $(button).addEventListener("click", () => {
      if ($(button).disabled || !canVote()) return;
      if (!globalThis.crypto?.randomUUID) { notice("Voting requires HTTPS or localhost.", true); return; }
      pendingOrder = Object.freeze({ code, id: crypto.randomUUID(), kind: "vote", ballotDay: state.jury.day, targetId: withdraw ? "" : $("jury-target").value });
      sendOrder();
    });
  }

  for (const kind of ["start", "pause", "resume", "skip-day", "cancel", "leave"]) {
    const start = kind === "start";
    $(start ? "start-form" : `${kind}-button`).addEventListener(start ? "submit" : "click", async (event) => {
      event.preventDefault();
      if (busy || pendingOrder || !synchronized || $(`${kind}-button`).disabled) return;
      if (["cancel", "leave"].includes(kind) && !confirm(kind === "cancel" ? "Cancel this match for all players?" : "Leave this lobby? You will need to join again to return.")) return;
      const request = { code, kind };
      if (start) {
        request.boardSize = $("board-side").valueAsNumber;
        request.rollover = $("rollover").value;
      }
      if (kind === "skip-day") request.day = state.day;
      setBusy(true);
      try {
        const data = await api("/api/manage", request);
        if (typeof data.ok !== "boolean") throw new APIError("Management result is uncertain. Check the latest state before trying again.", 200, false);
        notice(data.message || (data.ok ? "Match updated." : "Request rejected."), !data.ok);
        if (data.ok && kind === "leave") { session = null; returnToEntry(); }
        else await refresh();
      } catch (error) { notice(`${error.message} Check the latest state before repeating a management request.`, true); await refresh(); }
      finally { setBusy(false); }
    });
  }

  $("back-button").addEventListener("click", () => {
    if (busy || pendingOrder) return;
    returnToEntry();
    notice(session ? "You are still signed in. Reload to return to your match." : "You left spectator view.");
  });

  $("logout-button").addEventListener("click", async () => {
    if (busy || pendingOrder) return;
    if (!confirm("Log out of this browser? This only clears your session, not your tank. You can return only with a saved recovery token. Without one, access may be lost.")) return;
    setBusy(true);
    try {
      const data = await api("/api/logout", {});
      if (data.ok === false) throw new APIError(data.message || "Log out failed.", 200);
      session = null;
      $("recovery-token").value = "";
      $("token-panel").hidden = true;
      returnToEntry();
      notice("Logged out. Use your recovery token to return to the match.");
    } catch (error) { notice(`${error.message} Session clearing could not be confirmed.`, true); }
    finally { setBusy(false); }
  });

  async function copy(text, success, fallbackInput) {
    try {
      await navigator.clipboard.writeText(text);
      notice(success);
    } catch {
      if (fallbackInput) { fallbackInput.focus(); fallbackInput.select(); }
      notice(fallbackInput ? "Clipboard unavailable. The token is selected for manual copying." : "Clipboard unavailable. Copy the match code from the match page.", true);
    }
  }
  $("copy-token").addEventListener("click", () => copy($("recovery-token").value, "Recovery token copied. Store it securely and do not share it.", $("recovery-token")));
  $("copy-code").addEventListener("click", () => copy(code, "Match code copied. Friends should join from a different browser or profile."));
  $("dismiss-token").addEventListener("click", () => {
    if (!confirm("Have you stored the recovery token securely? This page cannot show it again after dismissal.")) return;
    $("recovery-token").value = "";
    $("token-panel").hidden = true;
    if (code) $("copy-code").focus();
    else $("create-name").focus();
  });

  window.addEventListener("beforeunload", (event) => {
    if (pendingOrder || !$("token-panel").hidden) { event.preventDefault(); event.returnValue = ""; }
  });
  window.addEventListener("online", () => { if (code) refresh(); });
  setInterval(renderCountdown, 1000);

  async function initialize() {
    setBusy(true);
    try {
      const identity = await api("/api/session");
      if (!identity.code || !identity.playerId) throw new APIError("Session response is incomplete.", 200, false);
      session = { code: identity.code, playerId: identity.playerId };
      await enterMatch(identity.code);
    } catch (error) {
      if (error.status === 401) connection("Not signed in", "online");
      else {
        connection("Server unavailable", "offline");
        notice(`${error.message} Session recovery could not be checked. Reload to retry; the forms remain available when the backend is ready.`, true);
      }
    } finally { setBusy(false); }
  }
  initialize();
})();