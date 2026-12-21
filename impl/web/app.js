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
  let stream = null;
  let retryTimer, watchdog;
  let reconnectDelay = 1000;
  let liveGeneration = 0;
  let lastSignal = 0;
  let stopped = true;
  let boundaryAt = null;
  let remainingAt = null;
  let snapshotAt = 0;
  let snapshotMonotonic = 0;
  let synchronized = false;
  let juryOptions = "";
  let jurySelection = "";
  let juryRows = "";
  let boardDimension = 0;
  let automaticSize = true;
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
        headers: payload === undefined ? { Accept: "application/json" } : { Accept: "application/json", "Content-Type": payload instanceof Blob ? payload.type : "application/json", "X-Tank-Tactics": "1" },
        body: payload === undefined || payload instanceof Blob ? payload : JSON.stringify(payload),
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

  $("board-side").addEventListener("input", () => {
    automaticSize = false;
    $("use-recommendation").hidden = false;
    renderBoard();
  });
  $("use-recommendation").onclick = () => {
    automaticSize = true;
    renderControls();
    renderBoard();
  };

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
    $("edit-appearance").hidden = !you || !lobby;
    $("edit-appearance").disabled = !canManage;
    if (you && lobby) paintIcon($("my-icon"), you.appearance);
    else if ($("appearance-dialog").open) $("appearance-dialog").close();
    $("manage-title").textContent = host ? "Host controls" : "Lobby controls";
    $("manage-hint").hidden = !lobby;
    $("manage-hint").textContent = host ? "Share the code to invite players. At least two players are needed to start." : "The host will choose the board size and daily income time at start.";
    const startForm = $("start-form");
    if (host && lobby) {
      if (startForm.hidden) {
        automaticSize = true;
        $("rollover").value = state.rollover;
      }
      const side = state.recommendedSide;
      const count = players().length;
      const roster = count < 2 ? "the minimum of 2 players" : `${count} players`;
      const hint = `Recommended: ${side} × ${side} for ${roster} · Based on 14 players on a 15 × 15 board.`;
      if ($("board-recommendation").textContent !== hint) $("board-recommendation").textContent = hint;
      if (automaticSize) $("board-side").value = side;
      $("use-recommendation").hidden = automaticSize;
      $("use-recommendation").disabled = busy;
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
    renderHistory(ballot);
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
    const rowsKey = JSON.stringify(ballot.votes);
    if (juryRows !== rowsKey) {
      juryRows = rowsKey;
      $("jury-votes").replaceChildren(...ballot.votes.map(({jurorId, targetId}) => {
        const row = document.createElement("li");
        const target = byID.get(targetId);
        row.append(juryName(byID.get(jurorId)), " → ", target ? juryName(target, target.alive ? "" : " (eliminated)") : "No selection");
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

  const juryEvents = $("jury-events");
  let displayedBallot = null;
  let olderBallots = 0;

  function juryName(player, suffix = "") {
    const name = document.createElement("span");
    name.className = "jury-name";
    const icon = document.createElement("span");
    icon.setAttribute("aria-hidden", "true");
    paintIcon(icon, player.appearance);
    const text = document.createElement("span");
    text.textContent = player.name + suffix;
    name.append(icon, text);
    return name;
  }

  function ballotEntry({day, votes, awards}, live = false) {
    const entry = document.createElement("li");
    const label = document.createElement("span");
    label.className = "ballot-day";
    label.textContent = `Day ${day}${live ? " · Live" : ""}`;
    const details = document.createElement("div");
    const groups = new Map();
    for (const juror of players()) {
      const target = votes[juror.id];
      if (!target) continue;
      if (!groups.has(target)) groups.set(target, []);
      groups.get(target).push(juror);
    }
    for (const player of players()) {
      const voters = groups.get(player.id);
      if (!voters) continue;
      const line = document.createElement("div");
      line.className = "vote-group";
      // A target who had joined this ballot as a juror was already eliminated.
      // Later eliminations must not affect previously awarded AP.
      const eliminated = Object.hasOwn(votes, player.id);
      const bonus = live ? (eliminated ? 0 : Math.floor(voters.length / 3)) : (awards[player.id] ?? 0);
      const badge = document.createElement("span");
      badge.className = bonus ? "jury-bonus earned" : "jury-bonus";
      badge.textContent = `+${bonus} AP ${live ? "projected" : "awarded"}`;
      const supporters = document.createElement("div");
      supporters.className = "vote-supporters";
      supporters.append("Voted by");
      voters.forEach((voter, i) => supporters.append(juryName(voter, i < voters.length - 1 ? "," : "")));
      line.append(juryName(player, eliminated ? " (eliminated)" : ""), badge, supporters);
      details.append(line);
    }
    if (!groups.size) details.textContent = live ? "No votes yet." : "No votes cast.";
    entry.append(label, details);
    return entry;
  }

  function loadOlderBallots() {
    const end = Math.max(0, olderBallots - 30);
    while (olderBallots > end) {
      juryEvents.append(ballotEntry(state.juryHistory[--olderBallots]));
    }
  }

  juryEvents.addEventListener("scroll", () => {
    if (juryEvents.scrollHeight - juryEvents.scrollTop - juryEvents.clientHeight < 100) loadOlderBallots();
  });

  function renderHistory(ballot) {
    $("jury-history").hidden = !ballot;
    if (ballot === displayedBallot) return;
    displayedBallot = ballot;
    if (!ballot) {
      juryEvents.replaceChildren();
      olderBallots = 0;
      return;
    }
    const votes = Object.fromEntries(ballot.votes.map(v => [v.jurorId, v.targetId]));
    const live = ballotEntry({day: ballot.day, votes}, true);
    // Closed ballots are immutable. Keep their nodes when a live vote changes.
    if (juryEvents.firstElementChild) juryEvents.firstElementChild.replaceWith(live);
    else juryEvents.append(live);
    const records = state.juryHistory || [];
    const shown = juryEvents.childElementCount - 1;
    if (!shown) {
      olderBallots = records.length;
      loadOlderBallots();
    } else {
      for (let i = olderBallots + shown; i < records.length; i++) {
        live.after(ballotEntry(records[i]));
      }
    }
  }

  function paintIcon(node, appearance) {
    const key = JSON.stringify(appearance ?? null);
    if (node.dataset.appearance === key) return;
    node.dataset.appearance = key;
    node.classList.toggle("player-icon", !!appearance);
    node.replaceChildren();
    if (!appearance) return;
    node.style.setProperty("--marker", appearance.color);
    if (appearance.avatar) {
      const img = new Image();
      img.alt = "";
      img.onerror = () => { if (node.contains(img)) node.textContent = "◆"; };
      img.src = `/api/avatar/${appearance.avatar}?code=${encodeURIComponent(code)}`;
      node.append(img);
    } else node.textContent = appearance.icon;
  }

  const dialog = $("appearance-dialog");
  const picture = $("picture");
  const color = $("player-color");
  const crop = $("crop");
  let draft, bitmap, imageVersion = 0;

  function clearPicture() {
    imageVersion++;
    bitmap?.close();
    bitmap = null;
    picture.value = "";
    $("save-appearance").disabled = busy;
    $("crop-tools").hidden = true;
    crop.getContext("2d").clearRect(0, 0, crop.width, crop.height);
  }

  function preview() {
    draft.color = color.value;
    for (const button of $("icon-options").children) button.setAttribute("aria-pressed", String(!bitmap && draft.icon === button.textContent));
    for (const button of $("color-options").children) button.setAttribute("aria-pressed", String(button.value === draft.color));
    if (!bitmap) return paintIcon($("icon-preview"), draft);
    const side = Math.min(bitmap.width, bitmap.height) / $("zoom").valueAsNumber;
    const x = (bitmap.width - side) * $("crop-x").valueAsNumber / 100;
    const y = (bitmap.height - side) * $("crop-y").valueAsNumber / 100;
    const ctx = crop.getContext("2d");
    ctx.clearRect(0, 0, crop.width, crop.height);
    ctx.drawImage(bitmap, x, y, side, side, 0, 0, crop.width, crop.height);
    const marker = $("icon-preview");
    delete marker.dataset.appearance;
    marker.style.setProperty("--marker", draft.color);
    const small = document.createElement("canvas");
    small.width = small.height = 64;
    small.getContext("2d").drawImage(crop, 0, 0, 64, 64);
    marker.replaceChildren(small);
  }

  function appearanceError(message) {
    $("appearance-error").textContent = message;
    $("appearance-error").hidden = !message;
  }

  function fillPresets({icons, colors}) {
    for (const icon of icons) {
      const button = document.createElement("button");
      button.type = "button";
      button.textContent = icon;
      button.onclick = () => {
        clearPicture();
        draft = {icon};
        appearanceError("");
        preview();
      };
      $("icon-options").append(button);
    }
    for (const value of colors) {
      const button = document.createElement("button");
      button.type = "button";
      button.value = value;
      button.setAttribute("aria-label", `Color ${value}`);
      button.style.setProperty("--swatch", value);
      button.onclick = () => { color.value = value; preview(); };
      $("color-options").append(button);
    }
  }

  $("edit-appearance").onclick = async () => {
    setBusy(true);
    try {
      if (!$("icon-options").childElementCount) fillPresets(await api("/api/presets"));
      if (phase() !== "lobby" || !state.you) return;
      draft = {...state.you.appearance};
      color.value = draft.color;
      $("preview-name").textContent = state.you.name;
      appearanceError("");
      preview();
      dialog.showModal();
    } catch (error) { notice(error.message, true); }
    finally { setBusy(false); }
  };
  $("appearance-close").onclick = () => dialog.close();
  dialog.oncancel = event => { if (busy) event.preventDefault(); };
  dialog.onclose = () => {
    clearPicture();
    paintIcon($("icon-preview"), null);
  };
  for (const control of [color, $("zoom"), $("crop-x"), $("crop-y")]) control.oninput = preview;
  picture.onchange = async () => {
    const file = picture.files[0];
    if (!file) return;
    clearPicture();
    const version = imageVersion;
    $("save-appearance").disabled = true;
    appearanceError("");
    try {
      if (file.size > 5 * 1024 * 1024 || !["image/png", "image/jpeg", "image/webp"].includes(file.type)) throw new Error();
      const decoded = await createImageBitmap(file);
      if (version !== imageVersion) { decoded.close(); return; }
      if (Math.max(decoded.width, decoded.height) > 4096) { decoded.close(); throw new Error(); }
      bitmap = decoded;
      $("zoom").value = 1;
      $("crop-x").value = $("crop-y").value = 50;
      $("crop-tools").hidden = false;
    } catch {
      if (version === imageVersion) appearanceError("Choose a valid PNG, JPEG or WebP up to 5 MiB and 4096 × 4096.");
    } finally {
      if (version === imageVersion) {
        preview();
        $("save-appearance").disabled = false;
      }
    }
  };
  $("appearance-form").onsubmit = async event => {
    event.preventDefault();
    if (busy || !synchronized || phase() !== "lobby") return;
    setBusy(true);
    $("appearance-fields").disabled = $("appearance-close").disabled = true;
    try {
      if (bitmap) {
        const blob = await new Promise(resolve => crop.toBlob(resolve, "image/png"));
        if (!blob) throw new Error("Could not prepare picture.");
        await api(`/api/avatar?${new URLSearchParams({code, color: draft.color})}`, blob);
      } else await api("/api/appearance", {code, color: draft.color, icon: draft.icon});
      dialog.close();
      notice("Appearance saved for this match.");
    } catch (error) { appearanceError(error.message); }
    finally {
      $("appearance-fields").disabled = $("appearance-close").disabled = false;
      setBusy(false);
    }
  };

  function renderBoard() {
    const preview = phase() === "lobby" && isHost();
    const input = $("board-side");
    const size = preview ? input.valueAsNumber : state?.size;
    const board = $("board");
    if (board.classList.contains("preview") !== preview) {
      board.classList.toggle("preview", preview);
      board.inert = preview;
      boardDimension = 0;
      $("board-title").textContent = preview ? "Board preview" : "Board";
      document.querySelector(".battlefield .legend").hidden = preview;
      $("selection-text").hidden = preview;
    }
    // Guard against malformed responses allocating an unbounded board.
    const validSize = Number.isInteger(size) && size > 0 && size <= 100 && (!preview || input.validity.valid);
    $("board-empty").hidden = validSize;
    board.hidden = !validSize;
    $("board-size").textContent = validSize ? `${size} × ${size}` : "—";
    $("board-help").textContent = preview ? (validSize ? `${size * size} tiles · Tanks are placed when the match starts.` : "") : "Click a tank or an empty adjacent cell to select it.";
    if (!validSize) {
      $("board-empty").textContent = preview ? `Enter a whole number from ${input.min} to ${input.max} to preview the board.` : "The board is not available yet.";
      return;
    }
    if (boardDimension !== size) {
      const fragment = document.createDocumentFragment();
      cells.clear();
      board.style.setProperty("--size", String(size));
      for (let y = 0; y < size; y++) {
        for (let x = 0; x < size; x++) {
          if (preview) {
            const tile = document.createElement("span");
            tile.className = "cell";
            fragment.append(tile);
            continue;
          }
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
    if (preview) return;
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
      paintIcon(cell.glyph, tank?.appearance);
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
      const signature = JSON.stringify([state.size, ...list.map((p) => [p.id, p.name, p.x, p.y, p.appearance, p.id === state.hostId, p.id === state.you?.id])]);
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
        const marker = document.createElement("span");
        marker.setAttribute("aria-hidden", "true");
        paintIcon(marker, player.appearance);
        row.append(marker, info, badge);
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
    renderRoster();
    renderControls();
    renderBoard();
    renderEvents("public-events", state.publicEvents, "public-empty");
    renderEvents("private-events", state.you ? state.privateEvents : [], "private-empty");
    renderCountdown();
  }

  function applyState(data, full) {
    if (full) {
      if (data.code !== code || !Array.isArray(data.players) || !Array.isArray(data.publicEvents) || !Array.isArray(data.privateEvents)) throw new Error("Incomplete snapshot");
      if (state?.you && state.you.id !== data.you?.id) {
        pendingOrder = null;
        selection = null;
        $("retry-panel").hidden = true;
        notice("Player access changed. Showing the current permitted view.");
      }
      state = data;
    } else {
      const {changedPlayers, appendPublic, appendPrivate, appendJuryHistory, ...fields} = data;
      const next = {...state, ...fields};
      if (appendJuryHistory) next.juryHistory = (state.juryHistory || []).concat(appendJuryHistory);
      if (changedPlayers) {
        next.players = state.players.slice();
        for (const player of changedPlayers) {
          const index = next.players.findIndex(p => p.id === player.id);
          if (index < 0) throw new Error("Unknown player");
          next.players[index] = player;
        }
      }
      for (const [key, events] of [["publicEvents", appendPublic], ["privateEvents", appendPrivate]]) {
        if (!events) continue;
        if (events.some((event, i) => event.id !== state[key].length + i + 1)) throw new Error("History gap");
        next[key] = state[key].concat(events);
      }
      state = next;
    }
    if (full || "nextBoundary" in data) {
      snapshotMonotonic = performance.now();
      const boundary = typeof data.nextBoundary === "string" ? Date.parse(data.nextBoundary) : NaN;
      boundaryAt = Number.isFinite(boundary) ? boundary : null;
      remainingAt = typeof data.remainingSeconds === "number" && Number.isFinite(data.remainingSeconds) ? Math.max(0, data.remainingSeconds) : null;
    }
    synchronized = true;
    snapshotAt = Date.now();
    $("last-updated").textContent = `Updated ${new Date(snapshotAt).toLocaleTimeString()}`;
    renderState();
    if (["finished", "cancelled"].includes(state.status)) {
      stopStream();
      connection("Match ended", "online");
    }
  }

  function stopStream() {
    stopped = true;
    liveGeneration++;
    stream?.close();
    stream = null;
    clearTimeout(watchdog);
    clearTimeout(retryTimer);
  }

  // Resolve the initial lookup before navigating. Every reconnection starts
  // with an authoritative snapshot, never a patch against a stale baseline.
  function connectLive() {
    stopStream();
    stopped = false;
    const generation = liveGeneration;
    const query = `?code=${encodeURIComponent(code)}`;
    let ready = false;
    synchronized = false;
    renderControls();
    return new Promise(resolve => {
      function missing() {
        stopStream();
        synchronized = false;
        if (state) {
          connection("Match unavailable", "offline");
          $("last-updated").textContent = "Match no longer available.";
          notice("This match no longer exists. Use Back to matches to choose another.", true);
          renderControls();
        }
        resolve(false);
      }
      function disconnected() {
        if (generation !== liveGeneration) return;
        stream?.close();
        stream = null;
        clearTimeout(watchdog);
        synchronized = false;
        connection("Reconnecting…", "offline");
        $("last-updated").textContent = "Updates interrupted. Reconnecting automatically…";
        renderControls();
        retryTimer = setTimeout(connectLive, reconnectDelay);
        reconnectDelay = Math.min(30000, reconnectDelay * 2);
        resolve(true);
      }
      async function fallback() {
        try {
          const data = await api(`/api/state${query}`);
          if (generation !== liveGeneration) return;
          applyState(data, true);
          if (!stopped) {
            connection("Live stream unavailable · snapshot mode", "online");
            retryTimer = setTimeout(connectLive, 5000);
          }
          resolve(true);
        } catch (error) {
          if (generation !== liveGeneration) return;
          if (error.status === 404) missing(); else disconnected();
        }
      }
      if (!window.EventSource) return void fallback();
      const source = stream = new EventSource(`/api/events${query}`);
      function failed() {
        if (source !== stream) return;
        if (ready) return disconnected();
        source.close();
        stream = null;
        clearTimeout(watchdog);
        fallback();
      }
      function signal() {
        lastSignal = Date.now();
        clearTimeout(watchdog);
        watchdog = setTimeout(failed, ready ? 75000 : 12000);
      }
      source.onerror = failed;
      source.addEventListener("unavailable", event => {
        if (source !== stream) return;
        if (event.data === "404") missing(); else disconnected();
      });
      source.addEventListener("heartbeat", () => { if (source === stream) signal(); });
      for (const kind of ["snapshot", "update"]) {
        source.addEventListener(kind, event => {
          if (source !== stream) return;
          try {
            if (!ready && kind !== "snapshot") throw new Error("Snapshot required");
            ready = true;
            signal();
            connection("Live", "online");
            applyState(JSON.parse(event.data), kind === "snapshot");
            reconnectDelay = 1000;
            resolve(true);
          } catch { disconnected(); }
        });
      }
      signal();
    });
  }

  async function enterMatch(nextCode) {
    const normalized = String(nextCode).trim().toUpperCase();
    if (!/^[A-F0-9]{12}$/.test(normalized)) {
      notice("Enter a 12-character match code using 0–9 and A–F.", true);
      return false;
    }
    reconnectDelay = 1000;
    code = normalized;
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
    connection("Connecting", "");
    renderControls();
    // Only navigate after the first lookup. A missing game is not an outage.
    if (!await connectLive()) {
      code = "";
      connection(session ? "Signed in" : "Not signed in", "online");
      notice("Match not found. Check your match code.", true);
      return false;
    }
    history.replaceState(null, "", `/?match=${encodeURIComponent(code)}`);
    $("entry-view").hidden = true;
    $("game-view").hidden = false;
    return true;
  }

  for (const kind of ["create", "join"]) {
    $(`${kind}-form`).addEventListener("submit", async (event) => {
      event.preventDefault();
      if (busy || pendingOrder) return;
      const form = event.currentTarget;
      const values = Object.fromEntries(new FormData(form));
      for (const key of Object.keys(values)) values[key] = values[key].trim();
      if (Object.values(values).some((value) => !value)) { notice("Please complete every field with a non-empty value.", true); return; }
      setBusy(true);
      notice("");
      try {
        const data = await api(`/api/${kind}`, values);
        await enterMatch(data.code);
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
    try {
      if (!await enterMatch(value)) $("spectate-code").focus();
    } finally { setBusy(false); }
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
    } catch (error) {
      if (error.definitive) {
        pendingOrder = null;
        notice(error.message, true);
        if (error.status === 401 && !stopped) connectLive();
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
        if (data.ok && kind === "leave") location.replace("/");
      } catch (error) { notice(`${error.message} Check the latest state before repeating a management request.`, true); if (!stopped) connectLive(); }
      finally { setBusy(false); }
    });
  }

  $("back-button").addEventListener("click", () => {
    if (busy || pendingOrder) return;
    location.assign("/");
  });

  const accountChannel = new BroadcastChannel("alliances-account");
  accountChannel.onmessage = () => location.reload();

  async function logout(all) {
    if (busy || pendingOrder) return;
    if (all && !confirm("Log out of all sessions, including this browser?")) return;
    setBusy(true);
    try {
      await api(all ? "/api/auth/logout-all" : "/api/auth/logout", {});
      accountChannel.postMessage("changed");
      location.replace("/");
    } catch (error) { notice(`${error.message} Session clearing could not be confirmed.`, true); }
    finally { setBusy(false); }
  }
  for (const id of ["logout-button", "signout", "logout-all"]) $(id).onclick = () => logout(id === "logout-all");

  async function copy(text, success) {
    try {
      await navigator.clipboard.writeText(text);
      notice(success);
    } catch {
      notice(`Clipboard unavailable. Copy manually: ${text}`, true);
    }
  }
  $("copy-code").onclick = () => copy(code, "Match code copied.");
  $("copy-invite").onclick = () => copy(`${location.origin}/join/${encodeURIComponent(code)}`, "Invitation link copied.");
  $("copy-codes").onclick = async () => {
    try {
      await navigator.clipboard.writeText($("codes-list").textContent);
      $("copy-codes").textContent = "Copied";
    } catch { $("copy-codes").textContent = "Select and copy manually"; }
  };
  $("codes-dialog").oncancel = event => event.preventDefault();
  $("saved-codes").onclick = () => {
    $("codes-list").textContent = "";
    $("codes-dialog").close();
    location.reload();
  };

  window.addEventListener("beforeunload", (event) => {
    if (pendingOrder || $("codes-dialog").open) { event.preventDefault(); event.returnValue = ""; }
  });
  window.addEventListener("pagehide", stopStream);
  window.addEventListener("pageshow", event => { if (event.persisted) location.reload(); });
  window.addEventListener("online", () => { if (!stopped && !busy) connectLive(); });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && !stopped && !busy && Date.now() - lastSignal > 60000) connectLive();
  });
  setInterval(renderCountdown, 1000);

  let mode = "login";
  function authMode(next) {
    mode = next;
    const form = $("auth-form");
    const fields = form.elements;
    form.reset();
    for (const button of document.querySelectorAll("[data-mode]")) button.setAttribute("aria-pressed", String(button.dataset.mode === mode));
    $("entry-title").textContent = $("auth-submit").textContent = {login: "Sign in", register: "Create account", recover: "Reset password"}[mode];
    $("recovery-field").hidden = fields.code.disabled = mode !== "recover";
    fields.code.required = mode === "recover";
    $("confirm-field").hidden = fields.confirm.disabled = mode === "login";
    fields.confirm.required = mode !== "login";
    fields.password.minLength = mode === "login" ? 1 : 12;
    fields.password.autocomplete = mode === "login" ? "current-password" : "new-password";
    $("password-label").textContent = mode === "recover" ? "New password" : "Password";
    $("auth-help").textContent = mode === "login" ? "One account for all your games. Your player name can differ in each match." : "Use 12–256 characters. Keep your recovery codes somewhere safe; there is no email reset.";
  }
  for (const button of document.querySelectorAll("[data-mode]")) button.onclick = () => authMode(button.dataset.mode);

  for (const id of ["auth", "password", "codes"]) {
    $(`${id}-form`).onsubmit = async event => {
      event.preventDefault();
      if (busy) return;
      const form = event.currentTarget;
      const kind = id === "auth" ? mode : id;
      const values = Object.fromEntries(new FormData(form));
      if (values.confirm !== undefined && values.confirm !== (values.newPassword ?? values.password)) return notice("Passwords do not match.", true);
      delete values.confirm;
      if (kind === "recover") {
        values.newPassword = values.password;
        delete values.password;
      }
      if (kind === "codes" && !confirm("Replace all unused recovery codes? The old codes will stop working.")) return;
      setBusy(true);
      notice("");
      try {
        const data = await api(`/api/auth/${kind}`, values);
        form.reset();
        if (kind !== "codes") accountChannel.postMessage("changed");
        if (data.recoveryCodes) {
          $("codes-list").textContent = data.recoveryCodes.join("\n");
          $("codes-dialog").showModal();
        } else location.reload();
      } catch (error) { notice(error.message, true); }
      finally { setBusy(false); }
    };
  }

  async function listSessions() {
    const sessions = await api("/api/auth/sessions");
    $("sessions").replaceChildren(...sessions.map(item => {
      const row = document.createElement("div");
      row.textContent = `${item.current ? "This browser" : "Other session"} · ${new Date(item.created).toLocaleString()} `;
      if (!item.current) {
        const revoke = document.createElement("button");
        revoke.className = "text-button";
        revoke.textContent = "Revoke";
        revoke.onclick = async () => {
          try { await api("/api/auth/revoke", {id: item.id}); await listSessions(); }
          catch (error) { notice(error.message, true); }
        };
        row.append(revoke);
      }
      return row;
    }));
  }
  $("settings-button").onclick = async () => {
    $("settings").hidden = !$("settings").hidden;
    if ($("settings").hidden) {
      $("password-form").reset(); $("codes-form").reset();
      return;
    }
    try { await listSessions(); } catch (error) { notice(error.message, true); }
  };

  function renderGames(games) {
    for (const game of games) {
      const link = document.createElement("a");
      link.className = "panel game-link";
      link.href = `/?match=${encodeURIComponent(game.code)}`;
      const body = document.createElement("span");
      const name = document.createElement("strong");
      name.textContent = game.name;
      const info = document.createElement("small");
      const details = [game.player, game.host && "Host", game.status === "lobby" ? `${game.total} joined` : `${game.alive}/${game.total} alive`];
      if (game.ap !== undefined) details.push(`${game.ap} AP`);
      if (game.voted !== undefined) details.push(game.voted ? "Juror · vote cast" : "Juror · vote pending");
      if (game.nextBoundary) details.push(`Rollover ${new Date(game.nextBoundary).toLocaleString()}`);
      info.textContent = details.filter(Boolean).join(" · ");
      body.append(name, info);
      const status = document.createElement("span");
      status.textContent = `${game.status}${game.nextBoundary ? ` · Day ${game.day}` : ""} →`;
      link.append(body, status);
      const past = ["finished", "cancelled"].includes(game.status);
      $(past ? "past-games" : "games").append(link);
    }
    $("archive").hidden = !$("past-games").childElementCount;
    if (!$("games").childElementCount) $("games").textContent = "No current games. Create a match or join with a code above.";
  }

  async function invitation(value) {
    const match = await api(`/api/state?code=${encodeURIComponent(value)}`);
    if (match.you) return enterMatch(match.code);
    $("invitation").hidden = false;
    $("invite-title").textContent = `Invitation · ${match.name}`;
    const host = match.players.find(p => p.id === match.hostId)?.name;
    const open = match.status === "lobby" && match.players.length < 32;
    const hint = !open ? "Joining is closed." : session ? "Choose your player name below to join." : "Sign in or create an account to join.";
    const count = match.players.length;
    $("invite-summary").textContent = `Host: ${host} · ${count} ${count === 1 ? "player" : "players"} · ${match.status}. ${hint}`;
    $("invite-open").onclick = () => enterMatch(match.code);
    $("invite-dismiss").onclick = () => location.replace("/");
    $("spectate-code").value = match.code;
    if (open && session) {
      $("join-code").value = match.code;
      $("invite-open").before(Object.assign(document.createElement("a"), {href: "#join-name", className: "button primary", textContent: "Choose player name"}));
    }
  }

  async function initialize() {
    setBusy(true);
    const query = new URLSearchParams(location.search);
    try {
      try { session = await api("/api/auth/me"); }
      catch (error) { if (error.status !== 401) throw error; }
      if (query.has("match")) {
        const requested = query.get("match");
        if (await enterMatch(requested)) return;
        history.replaceState(null, "", "/");
        $("spectate-code").value = requested;
      }
      $("entry-view").hidden = false;
      $("auth-card").hidden = !!session;
      for (const id of ["create-card", "join-card", "dashboard", "account-tools"]) $(id).hidden = !session;
      connection(session ? "Signed in" : "Not signed in", "online");
      if (session) {
        $("entry-title").textContent = "My games";
        $("account-name").textContent = session.username;
        $("codes-count").textContent = `${session.codesRemaining} unused codes. Replacing them invalidates the old set.`;
        renderGames(await api("/api/matches"));
      } else authMode("login");
      if (query.get("join")) await invitation(query.get("join"));
    } catch (error) { notice(error.message, true); }
    finally { setBusy(false); }
  }
  initialize();
})();