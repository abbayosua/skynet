(function () {
  "use strict";

  const state = {
    session: null,
    messages: new Map(),
    permissions: new Map(),
    busy: false,
    agentReady: false,
    provider: "",
    model: "",
    workingDir: "",
    agentStatus: "idle",
    connection: "connecting",
  };

  const el = {
    sessionTitle: document.getElementById("session-title"),
    connection: document.getElementById("connection"),
    model: document.getElementById("model"),
    provider: document.getElementById("provider"),
    cwd: document.getElementById("cwd"),
    messages: document.getElementById("messages"),
    agentStatus: document.getElementById("agent-status"),
    todos: document.getElementById("todo-list"),
    permissionPanel: document.getElementById("permission-panel"),
    permissions: document.getElementById("permissions"),
    prompt: document.getElementById("prompt"),
    send: document.getElementById("send"),
    cancel: document.getElementById("cancel"),
    toast: document.getElementById("toast"),
  };

  let toastTimer = 0;
  let eventSource = null;
  let loadingState = false;
  let loadStateQueued = false;
  let stateVersion = 0;

  function markStateChanged() {
    stateVersion++;
  }

  function showToast(message) {
    el.toast.textContent = message;
    el.toast.classList.remove("hidden");
    window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(function () {
      el.toast.classList.add("hidden");
    }, 5000);
  }

  async function api(path, options) {
    const opts = options || {};
    opts.credentials = "same-origin";
    opts.headers = Object.assign({ Accept: "application/json" }, opts.headers || {});
    if (opts.body !== undefined && !opts.headers["Content-Type"]) {
      opts.headers["Content-Type"] = "application/json";
    }
    const res = await fetch(path, opts);
    if (!res.ok) {
      let message = res.status + " " + res.statusText;
      try {
        const body = await res.json();
        if (body && body.error) {
          message = body.error;
        }
      } catch (_) {
        // ignore
      }
      throw new Error(message);
    }
    if (res.status === 204) {
      return null;
    }
    return res.json();
  }

  async function loadState() {
    if (loadingState) {
      loadStateQueued = true;
      return;
    }
    loadingState = true;
    const version = stateVersion;
    try {
      const data = await api("/api/state");
      if (version !== stateVersion) {
        loadStateQueued = true;
        return;
      }
      state.session = data.session || null;
      state.busy = !!data.busy;
      state.agentReady = !!data.agent_ready;
      state.provider = data.provider || "";
      state.model = data.model || "";
      state.workingDir = data.working_dir || "";

      state.messages.clear();
      (data.messages || []).forEach(function (message) {
        state.messages.set(message.id, message);
      });
      state.permissions.clear();
      (data.permissions || []).forEach(function (permission) {
        state.permissions.set(permission.id, permission);
      });

      renderAll();
    } catch (err) {
      showToast("Failed to load state: " + err.message);
    } finally {
      loadingState = false;
      if (loadStateQueued) {
        loadStateQueued = false;
        loadState();
      }
    }
  }

  function connect() {
    if (eventSource) {
      eventSource.close();
    }
    state.connection = "connecting";
    renderHeader();

    eventSource = new EventSource("/api/events");
    eventSource.onopen = function () {
      state.connection = "live";
      renderHeader();
      loadState();
    };
    eventSource.onerror = function () {
      state.connection = "reconnecting";
      renderHeader();
    };

    eventSource.addEventListener("session_changed", function () {
      markStateChanged();
      state.session = null;
      state.messages.clear();
      state.permissions.clear();
      state.busy = false;
      state.agentStatus = "waiting for session";
      renderAll();
      loadState();
    });

    eventSource.addEventListener("session", function (event) {
      const data = parseEvent(event);
      if (!data || !data.session) {
        return;
      }
      markStateChanged();
      if (!state.session || state.session.id === data.session.id) {
        state.session = data.session;
      }
      renderHeader();
      renderTodos();
    });

    eventSource.addEventListener("message", function (event) {
      const data = parseEvent(event);
      if (!data || !data.message) {
        return;
      }
      markStateChanged();
      if (data.event_type === "deleted") {
        state.messages.delete(data.message.id);
      } else {
        state.messages.set(data.message.id, data.message);
      }
      renderMessages();
    });

    eventSource.addEventListener("agent", function (event) {
      const data = parseEvent(event);
      if (!data) {
        return;
      }
      if (data.session_id && state.session && data.session_id !== state.session.id) {
        return;
      }
      if (data.type === "activity_update") {
        state.agentStatus = data.activity || "working";
      } else if (data.type === "agent_finished") {
        state.agentStatus = "idle";
        window.setTimeout(loadState, 250);
      } else if (data.type === "agent_error" || data.type === "tool_error") {
        state.agentStatus = data.activity || data.type;
        window.setTimeout(loadState, 250);
      } else if (data.type === "re_authenticate") {
        state.agentStatus = "re-authentication required";
      }
      renderStatus();
    });

    eventSource.addEventListener("permission", function (event) {
      const data = parseEvent(event);
      if (!data || !data.request) {
        return;
      }
      markStateChanged();
      state.permissions.set(data.request.id, data.request);
      renderPermissions();
    });

    eventSource.addEventListener("permission_resolved", function (event) {
      const data = parseEvent(event);
      if (!data) {
        return;
      }
      markStateChanged();
      state.permissions.forEach(function (permission, id) {
        if (permission.tool_call_id === data.tool_call_id) {
          state.permissions.delete(id);
        }
      });
      renderPermissions();
      window.setTimeout(loadState, 150);
    });
  }

  function parseEvent(event) {
    try {
      return JSON.parse(event.data);
    } catch (err) {
      console.error("Failed to parse event", err);
      return null;
    }
  }

  function renderAll() {
    renderHeader();
    renderMessages();
    renderTodos();
    renderPermissions();
    renderStatus();
    renderComposer();
  }

  function renderHeader() {
    el.sessionTitle.textContent = state.session ? state.session.title || "Untitled session" : "Waiting for session...";

    el.connection.textContent = state.connection;
    el.connection.className = "pill " + (state.connection === "live" ? "pill-live" : "pill-warn");

    setPill(el.model, state.model);
    setPill(el.provider, state.provider);

    if (state.workingDir) {
      el.cwd.textContent = state.workingDir;
      el.cwd.title = state.workingDir;
      el.cwd.classList.remove("hidden");
    } else {
      el.cwd.classList.add("hidden");
    }
  }

  function setPill(node, value) {
    if (!value) {
      node.textContent = "";
      node.classList.add("hidden");
      return;
    }
    node.textContent = value;
    node.title = value;
    node.classList.remove("hidden");
  }

  function renderStatus() {
    let status = state.agentStatus || "idle";
    if (state.busy && status === "idle") {
      status = "working";
    }
    el.agentStatus.textContent = status;
  }

  function renderTodos() {
    el.todos.replaceChildren();
    const todos = state.session && state.session.todos ? state.session.todos : [];
    if (!todos.length) {
      return;
    }
    todos.forEach(function (todo) {
      const row = document.createElement("div");
      row.className = "todo todo-" + (todo.status || "pending");

      const dot = document.createElement("span");
      dot.className = "todo-dot";

      const text = document.createElement("span");
      text.textContent = todo.status === "in_progress" && todo.active_form ? todo.active_form : todo.content || "";

      row.append(dot, text);
      el.todos.append(row);
    });
  }

  function renderComposer() {
    const enabled = !!state.session && state.agentReady;
    el.send.disabled = !enabled;
    el.cancel.disabled = !state.session || !state.busy;
    el.prompt.disabled = !enabled;
    el.prompt.placeholder = state.session
      ? "Send a prompt..."
      : "Waiting for the TUI to open a session...";
  }

  function renderMessages() {
    const nearBottom = isNearBottom();
    const scrollTop = el.messages.scrollTop;
    el.messages.replaceChildren();

    const messages = Array.from(state.messages.values());
    if (!messages.length) {
      const empty = document.createElement("div");
      empty.className = "empty";
      empty.textContent = state.session ? "No messages yet." : "Waiting for a session from the TUI.";
      el.messages.append(empty);
      return;
    }

    messages.forEach(function (message) {
      el.messages.append(renderMessage(message));
    });

    if (nearBottom) {
      el.messages.scrollTop = el.messages.scrollHeight;
    } else {
      el.messages.scrollTop = scrollTop;
    }
  }

  function renderMessage(message) {
    const article = document.createElement("article");
    article.className = "message message-" + (message.role || "assistant");

    const head = document.createElement("div");
    head.className = "message-head";

    const role = document.createElement("span");
    role.className = "role role-" + (message.role || "assistant");
    role.textContent = message.role || "assistant";

    const meta = document.createElement("span");
    meta.textContent = [message.model, formatTime(message.created_at)].filter(Boolean).join(" · ");

    head.append(role, meta);

    const parts = document.createElement("div");
    parts.className = "parts";
    (message.parts || []).forEach(function (part) {
      const node = renderPart(part);
      if (node) {
        parts.append(node);
      }
    });

    article.append(head, parts);
    return article;
  }

  function renderPart(part) {
    switch (part.type) {
      case "text":
        return renderText(part);
      case "reasoning":
        return renderDetails("Reasoning", part.thinking, part.truncated);
      case "tool_call":
        return renderToolCall(part);
      case "tool_result":
        return renderToolResult(part);
      case "finish":
        return renderFinish(part);
      case "image_url":
        return renderImageURL(part);
      case "binary":
        return renderBinary(part);
      default:
        return renderDetails(part.type || "part", JSON.stringify(part, null, 2), false);
    }
  }

  function renderText(part) {
    const node = document.createElement("div");
    node.className = "text";
    if (part.html) {
      node.classList.add("markdown");
      node.innerHTML = part.html;
    } else {
      node.textContent = part.text || "";
    }
    if (part.truncated) {
      const note = document.createElement("span");
      note.className = "truncated-note";
      note.textContent = "[truncated]";
      node.append(note);
    }
    return node;
  }

  function renderDetails(title, text, truncated) {
    const details = document.createElement("details");
    const summary = document.createElement("summary");
    summary.textContent = title;
    const pre = document.createElement("pre");
    pre.textContent = (text || "") + (truncated ? "\n\n[truncated]" : "");
    details.append(summary, pre);
    return details;
  }

  function renderToolCall(part) {
    const title = "Tool call: " + (part.name || "unknown") + (part.finished ? "" : " (running)");
    return renderDetails(title, part.input || "", false);
  }

  function renderToolResult(part) {
    const details = document.createElement("details");
    const summary = document.createElement("summary");
    summary.textContent = "Tool result: " + (part.name || "unknown") + (part.is_error ? " (error)" : "");

    const body = document.createElement("div");

    if (part.mime_type && part.mime_type.indexOf("image/") === 0 && part.data) {
      const img = document.createElement("img");
      img.className = "image";
      img.alt = part.name || "image";
      img.src = "data:" + part.mime_type + ";base64," + part.data;
      body.append(img);
    }

    if (part.content) {
      const pre = document.createElement("pre");
      pre.className = part.is_error ? "tool-error" : "";
      pre.textContent = part.content;
      body.append(pre);
    }

    if (!part.content && !(part.mime_type && part.mime_type.indexOf("image/") === 0 && part.data) && part.data) {
      const pre = document.createElement("pre");
      pre.textContent = part.data;
      body.append(pre);
    }

    if (part.truncated) {
      const note = document.createElement("div");
      note.className = "permission-desc";
      note.textContent = "[truncated]";
      body.append(note);
    }

    details.append(summary, body);
    return details;
  }

  function renderFinish(part) {
    const node = document.createElement("div");
    node.className = "permission-desc";
    const reason = part.reason || "unknown";
    node.textContent = "finished: " + reason;
    if (part.message) {
      node.textContent += " — " + part.message;
    }
    return node;
  }

  function renderImageURL(part) {
    const node = document.createElement("div");
    node.className = "permission-desc";
    node.textContent = "image: " + (part.url || "");
    return node;
  }

  function renderBinary(part) {
    if (part.mime_type && part.mime_type.indexOf("image/") === 0 && part.data) {
      const img = document.createElement("img");
      img.className = "image";
      img.alt = part.path || "image";
      img.src = "data:" + part.mime_type + ";base64," + part.data;
      return img;
    }
    const details = document.createElement("details");
    const summary = document.createElement("summary");
    summary.textContent = "Attachment: " + (part.path || part.mime_type || "binary");
    const pre = document.createElement("pre");
    pre.textContent = [part.mime_type, part.truncated ? "[truncated]" : ""].filter(Boolean).join("\n");
    details.append(summary, pre);
    return details;
  }

  function renderPermissions() {
    el.permissions.replaceChildren();
    const permissions = Array.from(state.permissions.values());
    el.permissionPanel.classList.toggle("hidden", permissions.length === 0);

    permissions.forEach(function (permission) {
      const card = document.createElement("div");
      card.className = "permission-card";

      const title = document.createElement("div");
      title.className = "permission-title";
      title.textContent = permission.tool_name || "Permission required";

      const desc = document.createElement("div");
      desc.className = "permission-desc";
      desc.textContent = [permission.description, permission.action, permission.path].filter(Boolean).join("\n");

      const actions = document.createElement("div");
      actions.className = "permission-actions";

      actions.append(
        permissionButton(permission, "allow", "Allow once", ""),
        permissionButton(permission, "allow_session", "Allow for session", "secondary"),
        permissionButton(permission, "deny", "Deny", "danger")
      );

      card.append(title, desc, actions);
      el.permissions.append(card);
    });
  }

  function permissionButton(permission, action, label, extraClass) {
    const button = document.createElement("button");
    button.type = "button";
    button.textContent = label;
    if (extraClass) {
      button.className = extraClass;
    }
    button.addEventListener("click", async function () {
      button.disabled = true;
      try {
        await api("/api/permissions/" + encodeURIComponent(permission.id), {
          method: "POST",
          body: JSON.stringify({ action: action }),
        });
        state.permissions.delete(permission.id);
        renderPermissions();
      } catch (err) {
        button.disabled = false;
        showToast("Permission failed: " + err.message);
      }
    });
    return button;
  }

  async function sendPrompt() {
    const text = el.prompt.value.trim();
    if (!text) {
      return;
    }
    el.send.disabled = true;
    try {
      await api("/api/prompt", {
        method: "POST",
        body: JSON.stringify({ text: text }),
      });
      el.prompt.value = "";
      state.agentStatus = "queued";
      renderStatus();
      window.setTimeout(loadState, 250);
    } catch (err) {
      showToast("Send failed: " + err.message);
    } finally {
      renderComposer();
    }
  }

  async function cancelAgent() {
    el.cancel.disabled = true;
    try {
      await api("/api/cancel", { method: "POST", body: JSON.stringify({}) });
      state.agentStatus = "cancelling";
      renderStatus();
      window.setTimeout(loadState, 250);
    } catch (err) {
      showToast("Cancel failed: " + err.message);
      renderComposer();
    }
  }

  function isNearBottom() {
    const distance = el.messages.scrollHeight - el.messages.scrollTop - el.messages.clientHeight;
    return distance < 120;
  }

  function formatTime(unix) {
    if (!unix) {
      return "";
    }
    const date = new Date(unix * 1000);
    if (Number.isNaN(date.getTime())) {
      return "";
    }
    return date.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  }

  el.send.addEventListener("click", sendPrompt);
  el.cancel.addEventListener("click", cancelAgent);
  el.prompt.addEventListener("keydown", function (event) {
    if ((event.ctrlKey || event.metaKey) && event.key === "Enter") {
      event.preventDefault();
      sendPrompt();
    }
  });

  renderAll();
  loadState();
  connect();
})();
