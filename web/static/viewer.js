"use strict";

// GLBX CI viewer. Data comes from glbx-ci-ui: the latest run snapshot (polled
// while the run is active) and on-demand build/rebuild log blobs proxied from
// the registry.
(() => {
  const $ = (id) => document.getElementById(id);

  const statusLabels = {
    cached: "Cached",
    success: "Success",
    failure: "Failed",
    blocked: "Blocked",
    running: "Running",
    pending: "Pending",
  };

  const statusColors = {
    cached: "#a89984",
    running: "#458588",
    success: "#98971a",
    failure: "#cc241d",
    blocked: "#d65d0e",
    pending: "#fbf1c7",
  };

  const typeLabels = {
    "debian-pkg-build": "Package build",
    "debian-binary-pkg": "Binary package",
    "tooling-pkg-build": "Tooling build",
    rootfs: "Root filesystem",
    image: "Image",
  };

  const statuses = Object.keys(statusLabels);
  const statusPrecedence = ["failure", "blocked", "running", "pending", "success", "cached"];
  const formatCount = (value) => value.toLocaleString("en-US");

  const escapeHTML = (text) =>
    String(text).replace(
      /[&<>"']/g,
      (char) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[char],
    );

  const dotHTML = (status) =>
    `<span class="dot ${status}" style="--c:${statusColors[status]}"></span>`;

  const statusHTML = (status) =>
    `<span class="status ${status}" style="--c:${statusColors[status]}">${dotHTML(status)}${statusLabels[status]}</span>`;

  const phaseLabels = ["Build", "Rebuild", "Publish"];

  const phaseDescriptions = [
    "Build and upload blobs",
    "Rebuild and verify reproducibility",
    "Publish artifact cache alias",
  ];

  const stagesHTML = (node) =>
    node.phases
      .map(
        (state, index) =>
          `<span class="stage ${state}" style="--c:${statusColors[state] || "#7c6f64"}" title="${phaseDescriptions[index]}: ${statusLabels[state] || "Not started"}"><span class="dot"></span>${phaseLabels[index]}</span>`,
      )
      .join('<span class="stage-arrow">›</span>');

  // ---------------------------------------------------------------------------
  // Run data. graph is the static presentation graph of the run (layout computed
  // once by the scheduler); snapshot is the latest snapshot.
  let runId = "";
  let snapshot = null;
  let graph = null;
  let nodes = [];
  let order = [];
  let groups = new Map();
  let idByKey = new Map();
  const statusCounts = Object.fromEntries(statuses.map((status) => [status, 0]));
  const statusButtons = {};

  for (const status of statuses) {
    const button = document.createElement("button");
    button.className = "stat";
    button.title = `Filter ${statusLabels[status].toLowerCase()} targets`;
    button.onclick = () => {
      $("filter").value = $("filter").value === status ? "all" : status;
      applyFilters();
    };
    $("stats").append(button);
    statusButtons[status] = button;
    const option = document.createElement("option");
    option.value = status;
    option.textContent = statusLabels[status];
    $("filter").append(option);
  }

  function renderSummary() {
    const total = nodes.length;
    $("bar").innerHTML = total
      ? statuses
          .map(
            (status) =>
              `<span title="${statusLabels[status]}: ${statusCounts[status]}" style="width:${(100 * statusCounts[status]) / total}%;background:${statusColors[status]}"></span>`,
          )
          .join("")
      : "";
    for (const status of statuses) {
      statusButtons[status].innerHTML =
        `${dotHTML(status)}<strong>${formatCount(statusCounts[status])}</strong> ${statusLabels[status]}`;
    }
  }

  function initGraph(graphData) {
    graph = graphData;
    nodes = graphData.nodes.map((node, id) => ({
      id,
      key: node[0],
      name: node[1],
      group: node[2],
      type: node[3],
      arch: node[4],
      x: node[5],
      y: node[6],
      status: "pending",
      pred: [],
      succ: [],
      phases: [],
    }));
    idByKey = new Map(nodes.map((node) => [node.key, node.id]));
    for (const [from, to] of graphData.edges) {
      nodes[from].succ.push(to);
      nodes[to].pred.push(from);
    }
    order = graphData.order;
    order.forEach((id, index) => (nodes[id].order = index + 1));
    groups = new Map();
    for (const id of order) {
      const node = nodes[id];
      if (!groups.has(node.group)) {
        groups.set(node.group, { key: node.group, ids: [] });
      }
      groups.get(node.group).ids.push(id);
    }
    // Architecture filter options from the target metadata.
    const arches = [...new Set(nodes.map((node) => node.arch).filter(Boolean))].sort();
    const archSelect = $("arch");
    const previous = archSelect.value;
    archSelect.replaceChildren(
      new Option("All arches", "all"),
      ...arches.map((arch) => new Option(arch, arch)),
    );
    archSelect.value = arches.includes(previous) ? previous : "all";
    matchingIds = new Set(order);
    resize();
    fit(true);
  }

  function applySnapshot(incoming) {
    if (!incoming.graph || !incoming.graph.nodes) {
      return;
    }
    if (
      !graph ||
      graph.id !== incoming.graph.id ||
      graph.nodes.length !== incoming.graph.nodes.length
    ) {
      initGraph(incoming.graph);
    }
    snapshot = incoming;
    for (const status of statuses) {
      statusCounts[status] = 0;
    }
    for (const node of nodes) {
      node.status = statusLabels[incoming.states[node.id]] ? incoming.states[node.id] : "pending";
      statusCounts[node.status]++;
      const stages = incoming.stages && incoming.stages[node.id];
      node.phases =
        (node.status === "running" || node.status === "success" || node.status === "failure") &&
        stages &&
        stages[0]
          ? stages
          : [];
    }
    renderHeader(incoming.metadata || {});
    renderSummary();
    $("placeholder").classList.remove("show");
    applyFilters();
    if ($("modal").open) {
      refreshDetails();
    }
    // A details card named in the URL opens once its target is known.
    if (pendingKey) {
      if (openKey(pendingKey)) {
        pendingKey = "";
      } else if (incoming.finished) {
        pendingKey = "";
      }
    }
  }

  // Run identity: repository, trigger context, commit and run number.
  function link(text, url, className) {
    const content = className
      ? `<span class="${className}">${escapeHTML(text)}</span>`
      : escapeHTML(text);
    return url && /^https:\/\//.test(url)
      ? `<a href="${escapeHTML(url)}" target="_blank" rel="noopener">${content}</a>`
      : content;
  }

  function renderHeader(meta) {
    $("repo").innerHTML = meta.repository ? link(meta.repository, meta.repository_url) : "";
    const parts = [];
    if (meta.pr_number) {
      parts.push(`<span>${link("Pull request #" + meta.pr_number, meta.pr_url)}</span>`);
    } else if (meta.ref) {
      const eventLabel =
        {
          push: "Push",
          workflow_dispatch: "Manual",
          schedule: "Scheduled",
          merge_group: "Merge queue",
        }[meta.event] ||
        (meta.event
          ? meta.event[0].toUpperCase() + meta.event.slice(1).replace(/_/g, " ")
          : "Branch");
      parts.push(`<span>${escapeHTML(eventLabel)} ${link(meta.ref, meta.ref_url, "mono")}</span>`);
    }
    if (meta.commit) {
      parts.push(`<span>Commit ${link(meta.commit.slice(0, 7), meta.commit_url, "mono")}</span>`);
    }
    if (meta.run_number) {
      parts.push(
        `<span>${link("Run #" + meta.run_number + (meta.run_attempt > 1 ? " (attempt " + meta.run_attempt + ")" : ""), meta.run_url)}</span>`,
      );
    }
    $("runmeta").innerHTML = parts.join('<span class="sep">·</span>');
    document.title = meta.repository
      ? `${meta.repository} · GLBX build viewer`
      : "GLBX · Build viewer";
  }

  // ---------------------------------------------------------------------------
  // Grouped artifact tree.
  let archFilter = "all";
  let selected = -1;
  let selectedGroup = null;
  let hovered = -1;
  let matchingIds = new Set();
  let visibleGroups = [];
  let rowById = new Map();
  let groupRows = new Map();
  let navigation = [];
  const inArch = (node) => archFilter === "all" || node.arch === archFilter;

  function renderRows() {
    const tableWrap = $("tablewrap");
    const oldScroll = tableWrap.scrollTop;
    rowById = new Map();
    groupRows = new Map();
    navigation = [];
    const rows = [];
    for (const group of visibleGroups) {
      const expanded = group.key === selectedGroup;
      rows.push(
        `<tr class="group-row ${expanded ? "selected" : ""}" data-group="${escapeHTML(group.key)}" tabindex="-1" aria-expanded="${expanded}" aria-selected="${expanded && selected < 0}"><td>${statusHTML(group.status)}</td><td><span class="chevron">${expanded ? "▾" : "▸"}</span><span class="groupname">${escapeHTML(group.key)}</span></td><td></td><td></td></tr>`,
      );
      navigation.push({ group: group.key, id: -1 });
      if (expanded) {
        for (const id of group.ids) {
          if (!matchingIds.has(id)) {
            continue;
          }
          const node = nodes[id];
          rows.push(
            `<tr class="target ${selected === id ? "selected" : ""}" data-id="${id}" tabindex="-1" aria-selected="${selected === id}"><td>${statusHTML(node.status)}</td><td><span class="indent">↳</span></td><td class="targetkey" title="${escapeHTML(node.key)}">${escapeHTML(node.key)}</td><td><div class="stages">${stagesHTML(node)}</div></td></tr>`,
          );
          navigation.push({ group: group.key, id });
        }
      }
    }
    $("rows").innerHTML = rows.join("");
    for (const row of $("rows").children) {
      if (row.hasAttribute("data-id")) {
        rowById.set(+row.dataset.id, row);
      } else {
        groupRows.set(row.dataset.group, row);
      }
    }
    tableWrap.scrollTop = oldScroll;
    $("empty").style.display = visibleGroups.length || !graph ? "none" : "block";
  }

  function updateSelection() {
    const node = nodes[selected];
    $("details").disabled = !node;
    $("graphSel").innerHTML = node
      ? `<span class="selection-name mono">${escapeHTML(node.key)}</span> · ${statusHTML(node.status)}`
      : selectedGroup !== null
        ? `<span class="selection-name">${escapeHTML(selectedGroup)}</span>`
        : "";
    invalidate();
  }

  function applyFilters() {
    const oldArch = archFilter;
    archFilter = $("arch").value;
    if (oldArch !== archFilter) {
      hovered = -1;
      showTooltip(-1, 0, 0);
      edgesDirty = true;
    }
    for (const group of groups.values()) {
      group.status = statusPrecedence.find((status) =>
        group.ids.some((id) => inArch(nodes[id]) && nodes[id].status === status),
      );
    }
    const statusFilter = $("filter").value;
    const query = $("search").value.trim().toLowerCase();
    matchingIds = new Set(
      order.filter((id) => {
        const node = nodes[id];
        return (
          inArch(node) &&
          (statusFilter === "all" || node.status === statusFilter) &&
          (!query ||
            node.key.toLowerCase().includes(query) ||
            node.name.toLowerCase().includes(query) ||
            node.group.toLowerCase().includes(query))
        );
      }),
    );
    visibleGroups = [...groups.values()]
      .filter((group) => group.ids.some((id) => matchingIds.has(id)))
      .sort(
        (a, b) =>
          a.key.localeCompare(b.key, "en", { sensitivity: "base" }) ||
          a.key.localeCompare(b.key, "en"),
      );
    $("listCount").textContent = graph
      ? `Artifacts (${formatCount(nodes.filter(inArch).length)})`
      : "Artifacts";
    if (selectedGroup !== null && !visibleGroups.some((group) => group.key === selectedGroup)) {
      selectedGroup = null;
      selected = -1;
    } else if (selected >= 0 && !matchingIds.has(selected)) {
      selected = -1;
    }
    renderRows();
    updateSelection();
  }

  $("search").addEventListener("input", applyFilters);
  $("filter").addEventListener("change", applyFilters);
  $("arch").addEventListener("change", applyFilters);

  function scrollRow(row) {
    const tableWrap = $("tablewrap");
    if (!row) {
      return;
    }
    const rowRect = row.getBoundingClientRect();
    const wrapRect = tableWrap.getBoundingClientRect();
    if (rowRect.top < wrapRect.top + 32 || rowRect.bottom > wrapRect.bottom) {
      tableWrap.scrollTop += rowRect.top - wrapRect.top - (wrapRect.height - rowRect.height) / 2;
    }
  }

  function selectGroup(key, toggle = true) {
    if (toggle && selectedGroup === key) {
      selectedGroup = null;
      selected = -1;
    } else {
      selectedGroup = key;
      selected = -1;
    }
    renderRows();
    updateSelection();
    if (selectedGroup !== null) {
      scrollRow(groupRows.get(selectedGroup));
    }
  }

  function selectTarget(id, source = "graph") {
    if (id < 0 || !nodes[id]) {
      return;
    }
    if (!matchingIds.has(id)) {
      $("search").value = "";
      $("filter").value = "all";
      if (!inArch(nodes[id])) {
        $("arch").value = "all";
      }
      applyFilters();
    }
    selected = id;
    selectedGroup = nodes[id].group;
    renderRows();
    updateSelection();
    scrollRow(rowById.get(id));
    if (source !== "graph") {
      ensureVisible(nodes[id]);
    }
  }

  function clearSelection() {
    selected = -1;
    selectedGroup = null;
    renderRows();
    updateSelection();
  }

  $("rows").addEventListener("click", (event) => {
    const row = event.target.closest("tr");
    if (!row) {
      return;
    }
    if (row.hasAttribute("data-id")) {
      selectTarget(+row.dataset.id, "list");
    } else if (row.hasAttribute("data-group")) {
      selectGroup(row.dataset.group);
    }
  });

  // ---------------------------------------------------------------------------
  // Canvas graph, world-space positions from the scheduler's layout.
  const canvas = $("graph");
  const graphContext = canvas.getContext("2d");
  const edgeCanvas = document.createElement("canvas");
  const edgeContext = edgeCanvas.getContext("2d");
  let viewWidth = 1;
  let viewHeight = 1;
  let pixelRatio = 1;
  let scale = 1;
  let fitScale = 1;
  let panX = 0;
  let panY = 0;
  let drawFrame = 0;
  let edgesDirty = true;
  let drag = null;

  function invalidate(edges = false) {
    if (edges) {
      edgesDirty = true;
    }
    if (!drawFrame) {
      drawFrame = requestAnimationFrame(draw);
    }
  }

  function fit(all = false) {
    if (!graph) {
      return;
    }
    fitScale = Math.max(
      0.02,
      Math.min((viewWidth - 38) / graph.width, (viewHeight - 38) / graph.height),
    );
    scale = fitScale;
    panX = (viewWidth - graph.width * scale) / 2;
    panY = (viewHeight - graph.height * scale) / 2;
    invalidate(true);
  }

  function resize() {
    const rect = canvas.getBoundingClientRect();
    if (!rect.width || !rect.height) {
      return;
    }
    viewWidth = rect.width;
    viewHeight = rect.height;
    pixelRatio = Math.min(window.devicePixelRatio || 1, 2);
    canvas.width = Math.round(viewWidth * pixelRatio);
    canvas.height = Math.round(viewHeight * pixelRatio);
    edgeCanvas.width = canvas.width;
    edgeCanvas.height = canvas.height;
    fit(true);
  }

  new ResizeObserver(resize).observe($("grapharea"));

  function screenX(node) {
    return node.x * scale + panX;
  }

  function screenY(node) {
    return node.y * scale + panY;
  }

  function applyPixelRatio(context) {
    context.setTransform(pixelRatio, 0, 0, pixelRatio, 0, 0);
  }

  function clearCanvas(context) {
    applyPixelRatio(context);
    context.clearRect(0, 0, viewWidth, viewHeight);
  }

  function edgePath(context, from, to) {
    const fromX = screenX(from);
    const fromY = screenY(from);
    const toX = screenX(to);
    const toY = screenY(to);
    if (
      Math.max(fromX, toX) < -5 ||
      Math.min(fromX, toX) > viewWidth + 5 ||
      Math.max(fromY, toY) < -5 ||
      Math.min(fromY, toY) > viewHeight + 5
    ) {
      return;
    }
    context.moveTo(fromX, fromY);
    context.lineTo(toX, toY);
  }

  function drawEdges() {
    clearCanvas(edgeContext);
    if (graph) {
      edgeContext.strokeStyle = "rgba(168,153,132,0.015)";
      edgeContext.lineWidth = 0.65;
      edgeContext.beginPath();
      for (const [from, to] of graph.edges) {
        if (inArch(nodes[from]) && inArch(nodes[to])) {
          edgePath(edgeContext, nodes[from], nodes[to]);
        }
      }
      edgeContext.stroke();
    }
    edgesDirty = false;
  }

  function circlePath(node, radius) {
    graphContext.beginPath();
    graphContext.arc(screenX(node), screenY(node), radius, 0, Math.PI * 2);
  }

  function draw() {
    drawFrame = 0;
    if (edgesDirty) {
      drawEdges();
    }
    clearCanvas(graphContext);
    graphContext.drawImage(edgeCanvas, 0, 0, viewWidth, viewHeight);
    const active = selected;
    // Highlight direct dependencies according to their current execution state.
    // A blocked dependency cannot satisfy the selected node, so it is red as well.
    if (active >= 0) {
      const node = nodes[active];
      const stateColor = (status) =>
        status === "cached" || status === "success"
          ? "#98971a"
          : status === "failure" || status === "blocked"
            ? "#cc241d"
            : "#d79921";
      for (const color of ["#98971a", "#cc241d", "#d79921"]) {
        graphContext.strokeStyle = color;
        graphContext.globalAlpha = 0.88;
        graphContext.lineWidth = 1.5;
        graphContext.beginPath();
        for (const id of node.pred) {
          if (stateColor(nodes[id].status) === color) {
            edgePath(graphContext, nodes[id], node);
          }
        }
        graphContext.stroke();
      }
      graphContext.strokeStyle = "#458588";
      graphContext.globalAlpha = 0.86;
      graphContext.lineWidth = 1.5;
      graphContext.beginPath();
      for (const id of node.succ) {
        edgePath(graphContext, node, nodes[id]);
      }
      graphContext.stroke();
      graphContext.globalAlpha = 1;
    }
    let radius = Math.max(1.65, Math.min(7, 5.5 * scale));
    for (const node of nodes) {
      if (!inArch(node)) {
        continue;
      }
      let x = screenX(node);
      let y = screenY(node);
      if (x < -10 || x > viewWidth + 10 || y < -10 || y > viewHeight + 10) {
        continue;
      }
      graphContext.globalAlpha = !matchingIds.has(node.id) ? 0.13 : 1;
      graphContext.fillStyle = statusColors[node.status];
      circlePath(node, radius);
      graphContext.fill();
    }
    graphContext.globalAlpha = 1;
    if (selected >= 0) {
      const node = nodes[selected];
      graphContext.strokeStyle = "#ebdbb2";
      graphContext.lineWidth = 1.6;
      circlePath(node, radius + 4);
      graphContext.stroke();
      graphContext.fillStyle = statusColors[node.status];
      circlePath(node, radius + 1);
      graphContext.fill();
    }
    if (hovered >= 0 && hovered !== selected && nodes[hovered]) {
      graphContext.strokeStyle = "#d5c4a1";
      graphContext.lineWidth = 1.1;
      circlePath(nodes[hovered], radius + 3);
      graphContext.stroke();
    }
    $("zoomText").textContent = Math.round((scale / fitScale) * 100) + "%";
  }

  function hitTest(x, y) {
    let bestId = -1;
    let bestDistance = Math.max(3, Math.min(11, 5.5 * scale + 3)) ** 2;
    for (const node of nodes) {
      if (!inArch(node)) {
        continue;
      }
      let distance = (screenX(node) - x) ** 2 + (screenY(node) - y) ** 2;
      if (distance < bestDistance) {
        bestDistance = distance;
        bestId = node.id;
      }
    }
    return bestId;
  }

  function pointerPosition(event) {
    const rect = canvas.getBoundingClientRect();
    return [event.clientX - rect.left, event.clientY - rect.top];
  }

  function showTooltip(id, x, y) {
    const tip = $("tip");
    if (id < 0) {
      tip.style.display = "none";
      return;
    }
    const node = nodes[id];
    tip.innerHTML = `<strong>${escapeHTML(node.key)}</strong>${statusHTML(node.status)}`;
    tip.style.display = "block";
    tip.style.left = Math.max(4, Math.min(x + 12, viewWidth - tip.offsetWidth - 5)) + "px";
    tip.style.top = Math.max(4, Math.min(y + 12, viewHeight - tip.offsetHeight - 5)) + "px";
  }

  function zoomAt(factor, x, y) {
    if (!graph) {
      return;
    }
    const oldScale = scale;
    scale = Math.max(
      Math.min(fitScale * 0.55, ((viewHeight - 50) / graph.height) * 0.8),
      Math.min(fitScale * 22, scale * factor),
    );
    panX = x - ((x - panX) * scale) / oldScale;
    panY = y - ((y - panY) * scale) / oldScale;
    hovered = -1;
    showTooltip(-1, 0, 0);
    invalidate(true);
  }

  function ensureVisible(node) {
    const x = screenX(node);
    const y = screenY(node);
    if (x < 12 || x > viewWidth - 12 || y < 30 || y > viewHeight - 12) {
      panX = viewWidth / 2 - node.x * scale;
      panY = viewHeight / 2 - node.y * scale;
      invalidate(true);
    }
  }

  canvas.addEventListener(
    "wheel",
    (event) => {
      event.preventDefault();
      const [x, y] = pointerPosition(event);
      zoomAt(Math.exp(-event.deltaY * 0.0015), x, y);
    },
    { passive: false },
  );

  canvas.addEventListener("pointerdown", (event) => {
    if (event.button !== 0) {
      return;
    }
    const [x, y] = pointerPosition(event);
    drag = { x, y, tx: panX, ty: panY, moved: false };
    canvas.setPointerCapture(event.pointerId);
    canvas.classList.add("drag");
    showTooltip(-1, 0, 0);
  });

  canvas.addEventListener("pointermove", (event) => {
    const [x, y] = pointerPosition(event);
    if (drag) {
      if (Math.hypot(x - drag.x, y - drag.y) > 3) {
        drag.moved = true;
      }
      if (drag.moved) {
        panX = drag.tx + x - drag.x;
        panY = drag.ty + y - drag.y;
        hovered = -1;
        invalidate(true);
      }
      return;
    }
    const id = hitTest(x, y);
    if (id !== hovered) {
      hovered = id;
      invalidate();
    }
    canvas.style.cursor = id >= 0 ? "pointer" : "grab";
    showTooltip(id, x, y);
  });

  canvas.addEventListener("pointerup", (event) => {
    if (!drag) {
      return;
    }
    const [x, y] = pointerPosition(event);
    if (!drag.moved) {
      const id = hitTest(x, y);
      if (id >= 0) {
        selectTarget(id, "graph");
      } else {
        clearSelection();
      }
    }
    drag = null;
    canvas.classList.remove("drag");
  });

  canvas.addEventListener("pointercancel", () => {
    drag = null;
    canvas.classList.remove("drag");
  });

  canvas.addEventListener("pointerleave", () => {
    hovered = -1;
    showTooltip(-1, 0, 0);
    invalidate();
  });

  $("fit").onclick = () => fit(true);
  $("minus").onclick = () => zoomAt(1 / 1.35, viewWidth / 2, viewHeight / 2);
  $("plus").onclick = () => zoomAt(1.35, viewWidth / 2, viewHeight / 2);

  // ---------------------------------------------------------------------------
  // Details.
  let detailTarget = -1;
  let logKind = "build";
  const detailsOf = (id) => (snapshot && snapshot.details ? snapshot.details[String(id)] : null);

  function formatTime(timestamp) {
    if (!timestamp) {
      return "";
    }
    const date = new Date(timestamp);
    return isNaN(date)
      ? ""
      : date.toLocaleString("en-GB", { dateStyle: "medium", timeStyle: "medium" });
  }

  function formatDuration(start, end) {
    if (!start || !end) {
      return "";
    }
    let seconds = Math.max(0, Math.round((new Date(end) - new Date(start)) / 1000));
    const hours = Math.floor(seconds / 3600);
    const minutes = Math.floor((seconds % 3600) / 60);
    seconds %= 60;
    return hours ? `${hours}h ${minutes}m` : minutes ? `${minutes}m ${seconds}s` : `${seconds}s`;
  }

  function metaRows(node, details) {
    // Always the same 2x2 grid (state, type, worker, duration) plus at most one
    // wide card: the output manifest on success, the details on failure or
    // when blocked. Failure classification sits in the state card.
    const capitalize = (text) => (text ? text.charAt(0).toUpperCase() + text.slice(1) : text);
    details = details || {};
    let state = statusHTML(node.status);
    if (node.status === "failure") {
      state += ` <span class="statesub">· ${details.infra ? "Infrastructure error" : "Build failure"}</span>`;
    }
    const rows = [
      ["State", state],
      ["Artifact type", escapeHTML(typeLabels[node.type] || node.type)],
    ];
    rows.push([
      "Worker",
      details.worker
        ? `<span class="mono">${escapeHTML(details.worker)}</span> <span class="muted">· ${escapeHTML(details.worker_arch || "")}${details.worker_label ? " / " + escapeHTML(details.worker_label) : ""}</span>`
        : '<span class="muted">Not assigned</span>',
    ]);
    const timing = details.timing || {};
    if (timing.started_at || timing.assigned_at) {
      const end =
        timing.finished_at ||
        (snapshot && !snapshot.finished && node.status === "running"
          ? new Date().toISOString()
          : "");
      rows.push([
        timing.finished_at ? "Duration" : "Running for",
        `${escapeHTML(formatDuration(timing.started_at || timing.assigned_at, end)) || "—"} <span class="muted">· started ${escapeHTML(formatTime(timing.started_at || timing.assigned_at))}</span>`,
      ]);
    } else {
      rows.push(["Duration", '<span class="muted">Not started</span>']);
    }
    if (details.manifest && node.status === "success") {
      rows.push([
        `Output manifest <span class="dotsep">·</span> <span class="mono">${escapeHTML(details.manifest)}</span>`,
        manifestHTML(node, details.manifest),
        true,
        true,
      ]);
    }
    if (node.status === "failure") {
      const reason = capitalize(
        details.reason || (details.infra ? "infrastructure error" : "build failed"),
      );
      rows.push([
        "Details",
        `<div class="detailreason">${escapeHTML(reason)}</div>${details.message ? `<div class="mono detailmsg">${escapeHTML(details.message)}</div>` : ""}`,
        true,
        true,
      ]);
    }
    if (node.status === "blocked" && details.blocked_by) {
      rows.push([
        "Details",
        `<div class="detailreason">Blocked by a dependency that could not be built</div><div class="mono detailmsg">${idByKey.has(details.blocked_by) ? `<a href="${escapeHTML(targetHash(details.blocked_by))}">${escapeHTML(details.blocked_by)}</a>` : escapeHTML(details.blocked_by)}</div>`,
        true,
        true,
      ]);
    }
    return rows;
  }

  // Output manifests are fetched on demand through the frontend (which reads
  // the manifest blob from the registry) and cached by manifest hash; they are
  // immutable.

  const manifestCache = new Map(); // hash -> {state:'loading'|'ok'|'error', outputs, msg}
  function manifestHTML(node, hash) {
    let entry = manifestCache.get(hash);
    if (!entry) {
      entry = { state: "loading" };
      manifestCache.set(hash, entry);
      loadManifest(node, hash, entry);
    }
    if (entry.state === "loading") {
      return '<span class="muted">Loading outputs…</span>';
    }
    if (entry.state === "error") {
      return `<span class="muted">${escapeHTML(entry.msg)}</span>`;
    }
    if (!entry.outputs.length) {
      return '<span class="muted">No outputs</span>';
    }
    return `<div class="outputs" id="manifestList">${entry.outputs.map((output) => `<div class="output"><span class="mono name">${escapeHTML(output.name)}</span><span class="mono hash">${escapeHTML(output.hash)}</span></div>`).join("")}</div>`;
  }

  async function loadManifest(node, hash, entry) {
    try {
      const response = await fetch(
        `api/v1/runs/${encodeURIComponent(runId)}/manifest?target=${encodeURIComponent(node.key)}`,
      );
      if (!response.ok) {
        let message = "The output listing is not available.";
        try {
          const errorBody = await response.json();
          if (errorBody && errorBody.error) {
            message = `The output listing is not available: ${errorBody.error}.`;
          }
        } catch (error) {}
        throw new Error(message);
      }
      const body = await response.json();
      entry.outputs = Array.isArray(body.outputs) ? body.outputs : [];
      entry.state = "ok";
    } catch (error) {
      entry.state = "error";
      entry.msg = error.message || "The output listing is not available.";
      // Transient failures are retried the next time the details are rendered.
      setTimeout(() => {
        if (manifestCache.get(hash) === entry) {
          manifestCache.delete(hash);
        }
      }, 10000);
    }
    const target = nodes[detailTarget];
    const details = target && detailsOf(target.id);
    if ($("modal").open && details && details.manifest === hash) {
      renderDetails();
    }
  }

  function renderDetails() {
    const node = nodes[detailTarget];
    if (!node) {
      return;
    }
    const details = detailsOf(node.id);
    $("modalName").textContent = node.name;
    $("modalKey").textContent = node.key;
    const manifestList = $("manifestList");
    const manifestScrollTop = manifestList ? manifestList.scrollTop : 0;
    $("meta").innerHTML = metaRows(node, details)
      .map(
        ([label, html, wide, block]) =>
          `<div class="meta${wide ? " wide" : ""}"><small>${label}</small>${block ? `<div class="metabody">${html}</div>` : `<strong>${html}</strong>`}</div>`,
      )
      .join("");
    if ($("manifestList")) {
      $("manifestList").scrollTop = manifestScrollTop;
    }
    $("predLabel").textContent = `Direct dependencies (${node.pred.length})`;
    $("succLabel").textContent = `Direct dependents (${node.succ.length})`;
    for (const [listElement, list] of [
      [$("predList"), node.pred],
      [$("succList"), node.succ],
    ]) {
      const scrollTop = listElement.scrollTop;
      listElement.innerHTML = list.length
        ? list
            .slice()
            .sort((a, b) => nodes[a].order - nodes[b].order)
            .map(
              (id) =>
                `<button data-id="${id}" title="${escapeHTML(nodes[id].key)}">${dotHTML(nodes[id].status)}${escapeHTML(nodes[id].name)} <span class="muted">· ${escapeHTML(typeLabels[nodes[id].type] || nodes[id].type)}</span></button>`,
            )
            .join("")
        : '<span class="muted">None</span>';
      listElement.scrollTop = scrollTop;
    }
  }

  function openDetails() {
    if (selected < 0) {
      return;
    }
    if (detailTarget !== selected) {
      detailTarget = selected;
      setKind("build", false);
    }
    renderDetails();
    if (!$("modal").open) {
      $("modal").showModal();
    }
    setHashTarget(nodes[detailTarget].key);
    ensureLog();
  }

  // URL fragment: #<run> or #<run>/<target key> (URI-encoded) while a details
  // card is open, so a reload restores the card and links to it can be shared.
  let pendingKey = "";

  function parseHash() {
    const fragment = location.hash.slice(1);
    const slash = fragment.indexOf("/");
    let run = slash < 0 ? fragment : fragment.slice(0, slash);
    let key = "";
    try {
      run = decodeURIComponent(run);
      key = slash < 0 ? "" : decodeURIComponent(fragment.slice(slash + 1));
    } catch (error) {}
    return { run, key };
  }

  function targetHash(key) {
    return "#" + encodeURIComponent(runId) + (key ? "/" + encodeURIComponent(key) : "");
  }

  function setHashTarget(key) {
    const hash = targetHash(key);
    if (location.hash !== hash) {
      history.replaceState(null, "", hash);
    }
  }

  function openKey(key) {
    const id = idByKey.get(key);
    if (id === undefined) {
      return false;
    }
    selectTarget(id, "url");
    openDetails();
    return true;
  }

  function refreshDetails() {
    if (!nodes[detailTarget]) {
      return;
    }
    renderDetails();
    ensureLog();
  }

  $("details").onclick = openDetails;
  $("close").onclick = $("close2").onclick = () => $("modal").close();

  $("modal").addEventListener("click", (event) => {
    if (event.target === $("modal")) {
      const rect = $("modal").getBoundingClientRect();
      if (
        event.clientX < rect.left ||
        event.clientX > rect.right ||
        event.clientY < rect.top ||
        event.clientY > rect.bottom
      ) {
        $("modal").close();
      }
    }
    const button = event.target.closest(".deplist button");
    if (button) {
      selectTarget(+button.dataset.id, "graph");
      ensureVisible(nodes[selected]);
      openDetails();
    }
  });

  $("copyKey").onclick = async () => {
    const node = nodes[detailTarget];
    if (!node) {
      return;
    }
    try {
      await navigator.clipboard.writeText(node.key);
      $("copyKey").textContent = "Copied";
      setTimeout(() => ($("copyKey").textContent = "Copy artifact key"), 1200);
    } catch (error) {
      window.prompt("Copy artifact key", node.key);
    }
  };

  for (const button of [$("tabBuild"), $("tabRebuild")]) {
    button.onclick = () => setKind(button.dataset.kind, true);
  }

  function setKind(kind, load) {
    logKind = kind;
    for (const button of [$("tabBuild"), $("tabRebuild")]) {
      const active = button.dataset.kind === kind;
      button.classList.toggle("active", active);
      button.setAttribute("aria-selected", active);
    }
    $("logViewport").setAttribute("aria-label", kind === "build" ? "Build log" : "Rebuild log");
    if (load) {
      ensureLog();
    }
  }

  window.addEventListener("keydown", (event) => {
    if (
      $("modal").open ||
      ["INPUT", "SELECT", "TEXTAREA"].includes(document.activeElement.tagName)
    ) {
      return;
    }
    const key = event.key;
    if (!["ArrowDown", "ArrowUp", "Enter", "Escape"].includes(key)) {
      return;
    }
    if (key === "Enter" && document.activeElement.tagName === "BUTTON") {
      return;
    }
    event.preventDefault();
    if (key === "Escape") {
      clearSelection();
      return;
    }
    if (key === "Enter") {
      openDetails();
      return;
    }
    if (!navigation.length) {
      return;
    }
    let position = navigation.findIndex(
      (entry) => entry.group === selectedGroup && entry.id === selected,
    );
    position =
      position < 0
        ? 0
        : Math.max(0, Math.min(navigation.length - 1, position + (key === "ArrowDown" ? 1 : -1)));
    const entry = navigation[position];
    if (entry.id < 0) {
      selectGroup(entry.group, false);
    } else {
      selectTarget(entry.id, "keyboard");
    }
  });

  // ---------------------------------------------------------------------------
  // Logs: on-demand per target and phase, virtualized (bounded DOM rows),
  // multiline-aware and scaled for logs beyond the browser's scroll height.
  const LOG_ROW = 18;
  const LOG_PAD = 8;
  const LOG_BUFFER = 24;
  const LOG_MAX_SPACE = 8e6;
  const LOG_CACHE = 3;
  const logMetrics = {};
  window.glbxLogMetrics = logMetrics;

  const logCache = new Map(); // `${key}|${kind}|${digest}` -> parsed log
  let currentLog = null;
  let currentLogState = "";
  let logRequest = 0;
  let logSpace = null;
  let logWindow = null;
  let logFrame = 0;
  let logFirst = -1;
  let logLast = -1;
  let logCharWidth = 7;

  const SGR_CLASSES = {
    30: "ansi-black",
    31: "ansi-red",
    32: "ansi-green",
    33: "ansi-yellow",
    34: "ansi-blue",
    35: "ansi-magenta",
    36: "ansi-cyan",
    37: "ansi-white",
    90: "ansi-gray",
    91: "ansi-red",
    92: "ansi-green",
    93: "ansi-yellow",
    94: "ansi-blue",
    95: "ansi-magenta",
    96: "ansi-cyan",
    97: "ansi-white",
  };

  const CSI_PATTERN = /\x1b\[([0-9;?]*)([A-Za-z])/g;

  // applySGR updates a {fg,bold,dim} style from one SGR parameter list.
  function applySGR(style, params) {
    for (const code of (params || "0").split(";")) {
      if (code === "" || code === "0") {
        style.fg = "";
        style.bold = false;
        style.dim = false;
      } else if (code === "39") {
        style.fg = "";
      } else if (code === "1") {
        style.bold = true;
      } else if (code === "2") {
        style.dim = true;
      } else if (code === "22") {
        style.bold = false;
        style.dim = false;
      } else if (SGR_CLASSES[code]) {
        style.fg = SGR_CLASSES[code];
      }
    }
  }

  const styleClass = (style) =>
    [style.fg, style.bold ? "ansi-bold" : "", style.dim ? "ansi-dim" : ""]
      .filter(Boolean)
      .join(" ");

  function appendLogMessage(element, message, style) {
    let match;
    let lastIndex = 0;
    function appendPart(text) {
      if (!text) {
        return;
      }
      const className = styleClass(style);
      if (!className) {
        element.append(document.createTextNode(text));
      } else {
        const span = document.createElement("span");
        span.className = className;
        span.textContent = text;
        element.append(span);
      }
    }
    CSI_PATTERN.lastIndex = 0;
    while ((match = CSI_PATTERN.exec(message)) !== null) {
      appendPart(message.slice(lastIndex, match.index));
      lastIndex = CSI_PATTERN.lastIndex;
      if (match[2] === "m") {
        applySGR(style, match[1]);
      }
    }
    appendPart(message.slice(lastIndex));
  }

  function logPrefix(record) {
    return "[" + String(record.level).toUpperCase() + "] " + record.component + ": ";
  }

  function columnsOf(text) {
    if (text.includes("\x1b")) {
      text = text.replace(CSI_PATTERN, "");
    }
    if (!text.includes("\t")) {
      return text.length;
    }
    let columns = 0;
    for (const char of text) {
      columns += char === "\t" ? 8 - (columns % 8) : 1;
    }
    return columns;
  }

  // parseLog builds the visual-line index: one row per physical line, so that
  // multiline records never overlap later rows.
  function parseLog(raw) {
    let startTime = performance.now();
    const records = JSON.parse(raw);
    if (!Array.isArray(records)) {
      throw new Error("unexpected log format");
    }
    logMetrics.parseMs = Math.round(performance.now() - startTime);
    logMetrics.records = records.length;
    startTime = performance.now();
    let multilineRecords = 0;
    let maxColumns = 0;
    for (const record of records) {
      record.msg = String(record.msg ?? "");
      if (record.msg.includes("\n") || record.msg.includes("\r")) {
        multilineRecords++;
      }
    }
    let recordOfLine = null;
    let sublineOfLine = null;
    let count = records.length;
    const splits = new Map();
    if (multilineRecords) {
      const recordIndices = [];
      const sublineIndices = [];
      records.forEach((record, i) => {
        if (!(record.msg.includes("\n") || record.msg.includes("\r"))) {
          recordIndices.push(i);
          sublineIndices.push(0);
          return;
        }
        const lines = record.msg.replace(/\r\n?/g, "\n").split("\n");
        splits.set(i, lines);
        for (let k = 0; k < lines.length; k++) {
          recordIndices.push(i);
          sublineIndices.push(k);
        }
      });
      recordOfLine = Uint32Array.from(recordIndices);
      sublineOfLine = Uint32Array.from(sublineIndices);
      count = recordIndices.length;
    }
    for (let i = 0; i < records.length; i++) {
      const record = records[i];
      const prefixLength = logPrefix(record).length;
      const lines = splits.get(i);
      if (!lines) {
        maxColumns = Math.max(maxColumns, prefixLength + columnsOf(record.msg));
      } else {
        for (const line of lines) {
          maxColumns = Math.max(maxColumns, prefixLength + columnsOf(line));
        }
      }
    }
    logMetrics.indexMs = Math.round(performance.now() - startTime);
    return {
      records,
      recOf: recordOfLine,
      subOf: sublineOfLine,
      count,
      splits,
      starts: new Map(),
      maxColumns,
    };
  }

  // lineAt returns [record, text, initial ANSI style, first line of record].
  function lineAt(log, lineIndex) {
    const recordIndex = log.recOf ? log.recOf[lineIndex] : lineIndex;
    const subline = log.subOf ? log.subOf[lineIndex] : 0;
    const record = log.records[recordIndex];
    const lines = log.splits.get(recordIndex);
    if (!lines) {
      return [record, record.msg, { fg: "", bold: false, dim: false }, true];
    }
    let starts = log.starts.get(recordIndex);
    if (!starts) {
      starts = [];
      const style = { fg: "", bold: false, dim: false };
      for (const line of lines) {
        starts.push({ ...style });
        let match;
        CSI_PATTERN.lastIndex = 0;
        while ((match = CSI_PATTERN.exec(line)) !== null) {
          if (match[2] === "m") {
            applySGR(style, match[1]);
          }
        }
      }
      log.starts.set(recordIndex, starts);
    }
    return [record, lines[subline], { ...starts[subline] }, subline === 0];
  }

  function logGeometry(viewport) {
    const total = currentLog.count * LOG_ROW + 2 * LOG_PAD;
    const scaled = total > LOG_MAX_SPACE;
    return { scaled, space: scaled ? LOG_MAX_SPACE : total };
  }

  function renderLogWindow() {
    const viewport = $("logViewport");
    if (!currentLog || !logWindow || !viewport.clientHeight) {
      return;
    }
    const startTime = performance.now();
    const count = currentLog.count;
    const geometry = logGeometry(viewport);
    let first;
    let last;
    let top;
    if (!geometry.scaled) {
      const visibleFirst = Math.min(
        count - 1,
        Math.max(0, Math.floor((viewport.scrollTop - LOG_PAD) / LOG_ROW)),
      );
      const visibleLast = Math.min(
        count,
        Math.ceil((viewport.scrollTop + viewport.clientHeight - LOG_PAD) / LOG_ROW),
      );
      // Reuse the current window while the visible rows remain within its buffer.
      if (!(
        logFirst < 0 ||
        visibleFirst < logFirst + Math.min(8, logFirst) ||
        visibleLast > logLast - Math.min(8, count - logLast)
      )) {
        return recordWindowMetrics(startTime);
      }
      first = Math.max(0, visibleFirst - LOG_BUFFER);
      last = Math.min(count, visibleLast + LOG_BUFFER);
      top = LOG_PAD + first * LOG_ROW;
      if (first === logFirst && last === logLast) {
        return recordWindowMetrics(startTime);
      }
    } else {
      // Map the scroll position proportionally onto line indices.
      const rows = Math.max(1, (viewport.clientHeight - 2 * LOG_PAD) / LOG_ROW);
      const maxScroll = Math.max(1, geometry.space - viewport.clientHeight);
      const pos = Math.min(1, viewport.scrollTop / maxScroll) * Math.max(0, count - rows);
      const visibleFirst = Math.floor(pos);
      first = Math.max(0, visibleFirst - LOG_BUFFER);
      last = Math.min(count, Math.ceil(pos + rows) + LOG_BUFFER);
      top = viewport.scrollTop + LOG_PAD - (pos - first) * LOG_ROW;
    }
    const fragment = document.createDocumentFragment();
    let match = firstMatchFrom(first);
    for (let i = first; i < last; i++) {
      const [record, text, style, isFirstLine] = lineAt(currentLog, i);
      const lineElement = document.createElement("div");
      lineElement.className =
        "logline " +
        (["info", "debug", "warn", "error"].includes(record.level) ? record.level : "info");
      lineElement.dataset.line = i + 1;
      lineElement.textContent = isFirstLine
        ? logPrefix(record)
        : " ".repeat(logPrefix(record).length);
      if (text.includes("\x1b") || style.fg || style.bold || style.dim) {
        appendLogMessage(lineElement, text, style);
      } else {
        lineElement.append(document.createTextNode(text));
      }
      match = highlightMatches(lineElement, i, match);
      fragment.appendChild(lineElement);
    }
    logWindow.style.top = top + "px";
    logWindow.replaceChildren(fragment);
    logFirst = first;
    logLast = last;
    recordWindowMetrics(startTime);
  }

  function recordWindowMetrics(startTime) {
    const elapsed = performance.now() - startTime;
    logMetrics.lastWindowMs = +elapsed.toFixed(2);
    logMetrics.maxWindowMs = Math.max(logMetrics.maxWindowMs || 0, elapsed);
    logMetrics.renderedRows = logLast - logFirst;
  }

  function queueLogWindow() {
    if (!logFrame) {
      logFrame = requestAnimationFrame(() => {
        logFrame = 0;
        renderLogWindow();
      });
    }
  }

  function showLogNotice(html, className = "") {
    const viewport = $("logViewport");
    currentLog = null;
    logWindow = null;
    logFirst = logLast = -1;
    viewport.scrollTop = 0;
    viewport.scrollLeft = 0;
    const element = document.createElement("div");
    element.className = "lognotice" + (className ? " " + className : "");
    element.innerHTML = html;
    viewport.replaceChildren(element);
    $("logTop").disabled = $("logEnd").disabled = $("logSearch").disabled = true;
    closeSearch(false);
  }

  function logURL(node, kind) {
    return `api/v1/runs/${encodeURIComponent(runId)}/logs/${kind}?target=${encodeURIComponent(node.key)}`;
  }

  // logSituation describes what the log view shows for the target and phase.
  function logSituation(node, kind) {
    const details = detailsOf(node.id);
    const phase = kind === "build" ? 0 : 1;
    const word = kind === "build" ? "build" : "rebuild";
    if (node.status === "running") {
      // A phase's log blob is published before its phase reports success
      // (the build log with the staged outputs, the rebuild log only during
      // publish), so a running target's build log is servable as soon as the
      // build phase succeeded.
      const ref = details && details.logs ? details.logs[kind] : null;
      if (kind === "build" && ref && ref.digest && node.phases[0] === "success") {
        return { state: "log:" + ref.digest, ref };
      }
      const url =
        details && details.job_url && /^https:\/\//.test(details.job_url) ? details.job_url : "";
      return {
        state: "running:" + url,
        html:
          `Logs will be available once the ${word} is completed.` +
          (url
            ? ` Live logs can be viewed in the <a href="${escapeHTML(url)}" target="_blank" rel="noopener">GitHub Actions job output</a>.`
            : " Live logs can be viewed in the GitHub Actions job output."),
      };
    }
    if (node.status === "cached") {
      return {
        state: "cached",
        html: "This artifact was already available from the cache; it was not built in this run.",
      };
    }
    if (node.status === "pending") {
      return { state: "pending", html: "This artifact has not been built yet." };
    }
    if (node.status === "blocked") {
      return {
        state: "blocked",
        html: `This artifact was not built because a dependency ${details && details.blocked_by ? '(<span class="mono">' + escapeHTML(details.blocked_by) + "</span>) " : ""}could not be built.`,
      };
    }
    const ref = details && details.logs ? details.logs[kind] : null;
    if (ref && ref.digest) {
      return { state: "log:" + ref.digest, ref };
    }
    const phaseState = node.phases[phase];
    if (!details || !details.worker) {
      return {
        state: "none",
        html: `No ${word} was executed${details && details.reason ? " (" + escapeHTML(details.reason) + ")" : ""}.`,
      };
    }
    if (!phaseState || phaseState === "not-started") {
      return { state: "notrun", html: `The ${word} did not run.` };
    }
    return {
      state: "unavailable",
      html: `No ${word} log is available: it could not be published.`,
    };
  }

  async function ensureLog() {
    const node = nodes[detailTarget];
    if (!node || !$("modal").open) {
      return;
    }
    const situation = logSituation(node, logKind);
    const state = node.key + "|" + logKind + "|" + situation.state;
    if (state === currentLogState) {
      queueLogWindow();
      return;
    }
    currentLogState = state;
    const request = ++logRequest;
    $("logDownload").disabled = !situation.ref;
    if (!situation.ref) {
      showLogNotice(situation.html);
      return;
    }
    const cacheKey = node.key + "|" + logKind + "|" + situation.ref.digest;
    let log = logCache.get(cacheKey);
    if (!log) {
      showLogNotice(`Loading ${logKind} log…`);
      try {
        const startTime = performance.now();
        const response = await fetch(logURL(node, logKind));
        if (!response.ok) {
          let message = "";
          try {
            message = (await response.json()).error;
          } catch (error) {}
          throw new Error(message || "HTTP " + response.status);
        }
        let raw = await response.text();
        logMetrics.fetchMs = Math.round(performance.now() - startTime);
        if (request !== logRequest) {
          return;
        }
        await new Promise((resolve) => requestAnimationFrame(() => setTimeout(resolve, 0)));
        log = parseLog(raw);
        raw = null;
        logCache.set(cacheKey, log);
        while (logCache.size > LOG_CACHE) {
          logCache.delete(logCache.keys().next().value);
        }
      } catch (error) {
        if (request === logRequest) {
          logMetrics.error = String(error);
          showLogNotice("Log unavailable: " + escapeHTML(error.message || String(error)), "error");
          currentLogState = "";
        }
        return;
      }
      if (request !== logRequest) {
        return;
      }
    } else {
      logCache.delete(cacheKey);
      logCache.set(cacheKey, log);
    }
    showLog(log);
  }

  function showLog(log) {
    const viewport = $("logViewport");
    if (!log.count) {
      showLogNotice("The log is empty.");
      $("logDownload").disabled = false;
      return;
    }
    currentLog = log;
    logFirst = logLast = -1;
    // Size the horizontal extent once (including tab stops), so it does not jump
    // when the window is recycled.
    const measure = document.createElement("canvas").getContext("2d");
    measure.font = getComputedStyle(viewport).font;
    const charWidth = measure.measureText("M").width;
    logCharWidth = charWidth;
    logSpace = document.createElement("div");
    logSpace.className = "logspace";
    logSpace.style.height = logGeometry(viewport).space + "px";
    logSpace.style.width = Math.ceil(log.maxColumns * charWidth + 24) + "px";
    logWindow = document.createElement("div");
    logWindow.className = "logwindow";
    logSpace.appendChild(logWindow);
    viewport.replaceChildren(logSpace);
    viewport.scrollTop = 0;
    viewport.scrollLeft = 0;
    $("logTop").disabled = $("logEnd").disabled = $("logSearch").disabled = false;
    logMetrics.scrollHeight = viewport.scrollHeight;
    logMetrics.lines = log.count;
    searchLogChanged();
    renderLogWindow();
  }

  // ---------------------------------------------------------------------------
  // Log search over the whole in-memory log (not just the rendered window).
  // Typing only edits the query; Enter or the arrows commit it (a new query
  // rescans the log) and step to the next/previous match relative to the
  // current match, or to the viewport when that match is out of view. Every
  // match in rendered rows is highlighted, so manual scrolling shows them too.
  // Matches are case-insensitive, within one visual line, against the text as
  // rendered (prefix included, ANSI escapes stripped), so their offsets are
  // DOM text offsets of the row.
  const SEARCH_LIMIT = 100000;
  const search = {
    open: false,
    committed: "", // the query the matches belong to
    log: null, // the log they were computed for
    lines: new Int32Array(0), // per match, sorted: visual line
    cols: new Int32Array(0), // per match: offset in the rendered row text
    count: 0,
    length: 0, // match length (case-insensitive literal: the query length)
    capped: false, // SEARCH_LIMIT was reached
    current: -1, // selected match index
  };

  // searchText returns the rendered text of visual line i and the offset the
  // search starts at (continuation lines skip their blank prefix padding).
  function searchText(log, i) {
    const recordIndex = log.recOf ? log.recOf[i] : i;
    const subline = log.subOf ? log.subOf[i] : 0;
    const record = log.records[recordIndex];
    const lines = log.splits.get(recordIndex);
    let text = lines ? lines[subline] : record.msg;
    if (text.includes("\x1b")) {
      text = text.replace(CSI_PATTERN, "");
    }
    const prefix = logPrefix(record);
    return subline === 0 ? [prefix + text, 0] : [" ".repeat(prefix.length) + text, prefix.length];
  }

  function runSearch(query) {
    const startTime = performance.now();
    const log = currentLog;
    const pattern = new RegExp(query.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "gi");
    let lines = new Int32Array(1024);
    let cols = new Int32Array(1024);
    let count = 0;
    let capped = false;
    outer: for (let i = 0; i < log.count; i++) {
      const [text, from] = searchText(log, i);
      pattern.lastIndex = from;
      let found;
      while ((found = pattern.exec(text)) !== null) {
        if (count === SEARCH_LIMIT) {
          capped = true;
          break outer;
        }
        if (count === lines.length) {
          const grownLines = new Int32Array(lines.length * 2);
          const grownCols = new Int32Array(cols.length * 2);
          grownLines.set(lines);
          grownCols.set(cols);
          lines = grownLines;
          cols = grownCols;
        }
        lines[count] = i;
        cols[count] = found.index;
        count++;
      }
    }
    Object.assign(search, {
      committed: query,
      log,
      lines: lines.subarray(0, count),
      cols: cols.subarray(0, count),
      count,
      length: query.length,
      capped,
      current: -1,
    });
    logMetrics.searchMs = Math.round(performance.now() - startTime);
  }

  function clearMatches() {
    Object.assign(search, {
      committed: "",
      log: null,
      lines: new Int32Array(0),
      cols: new Int32Array(0),
      count: 0,
      length: 0,
      capped: false,
      current: -1,
    });
  }

  // lowerBound returns the first match index whose line is >= line.
  function lowerBound(line) {
    let low = 0;
    let high = search.count;
    while (low < high) {
      const mid = (low + high) >>> 1;
      if (search.lines[mid] < line) {
        low = mid + 1;
      } else {
        high = mid;
      }
    }
    return low;
  }

  function firstMatchFrom(line) {
    return search.count && search.log === currentLog ? lowerBound(line) : -1;
  }

  // highlightMatches wraps the matches of row element (visual line) in marks,
  // starting at match index k; it returns the first match of later lines.
  function highlightMatches(row, line, k) {
    if (k < 0 || k >= search.count || search.lines[k] !== line) {
      return k;
    }
    const ranges = [];
    for (; k < search.count && search.lines[k] === line; k++) {
      ranges.push([search.cols[k], search.cols[k] + search.length, k === search.current]);
    }
    const walker = document.createTreeWalker(row, NodeFilter.SHOW_TEXT);
    const textNodes = [];
    while (walker.nextNode()) {
      textNodes.push(walker.currentNode);
    }
    let offset = 0;
    let r = 0;
    for (const node of textNodes) {
      const text = node.data;
      const start = offset;
      const end = offset + text.length;
      offset = end;
      while (r < ranges.length && ranges[r][1] <= start) {
        r++;
      }
      if (r >= ranges.length || ranges[r][0] >= end) {
        continue;
      }
      const fragment = document.createDocumentFragment();
      let position = start;
      for (let j = r; j < ranges.length && ranges[j][0] < end; j++) {
        const from = Math.max(ranges[j][0], start);
        const to = Math.min(ranges[j][1], end);
        if (from > position) {
          fragment.append(text.slice(position - start, from - start));
        }
        const mark = document.createElement("mark");
        mark.className = ranges[j][2] ? "logmatch current" : "logmatch";
        mark.textContent = text.slice(from - start, to - start);
        fragment.append(mark);
        position = to;
      }
      if (position < end) {
        fragment.append(text.slice(position - start));
      }
      node.replaceWith(fragment);
    }
    return k;
  }

  // visibleLines returns the [first, last) visual lines in the viewport.
  function visibleLines() {
    const viewport = $("logViewport");
    const count = currentLog.count;
    const geometry = logGeometry(viewport);
    if (!geometry.scaled) {
      return [
        Math.max(0, Math.floor((viewport.scrollTop - LOG_PAD) / LOG_ROW)),
        Math.min(count, Math.ceil((viewport.scrollTop + viewport.clientHeight - LOG_PAD) / LOG_ROW)),
      ];
    }
    const rows = Math.max(1, (viewport.clientHeight - 2 * LOG_PAD) / LOG_ROW);
    const maxScroll = Math.max(1, geometry.space - viewport.clientHeight);
    const pos = Math.min(1, viewport.scrollTop / maxScroll) * Math.max(0, count - rows);
    return [Math.floor(pos), Math.min(count, Math.ceil(pos + rows))];
  }

  // revealMatch scrolls match k into view (vertically centred when it is not
  // already fully visible, horizontally when its columns are off screen).
  function revealMatch(k) {
    const viewport = $("logViewport");
    const line = search.lines[k];
    const count = currentLog.count;
    const geometry = logGeometry(viewport);
    const [first, last] = visibleLines();
    if (!geometry.scaled) {
      const top = LOG_PAD + line * LOG_ROW;
      if (top < viewport.scrollTop || top + LOG_ROW > viewport.scrollTop + viewport.clientHeight) {
        viewport.scrollTop = top - (viewport.clientHeight - LOG_ROW) / 2;
      }
    } else if (line <= first || line >= last - 1) {
      // Invert the proportional scroll mapping of the scaled geometry.
      const rows = Math.max(1, (viewport.clientHeight - 2 * LOG_PAD) / LOG_ROW);
      const maxScroll = Math.max(1, geometry.space - viewport.clientHeight);
      const pos = Math.max(0, Math.min(count - rows, line - (rows - 1) / 2));
      viewport.scrollTop = count > rows ? (pos / (count - rows)) * maxScroll : 0;
    }
    const [text] = searchText(currentLog, line);
    const left = 12 + columnsOf(text.slice(0, search.cols[k])) * logCharWidth;
    const right = 12 + columnsOf(text.slice(0, search.cols[k] + search.length)) * logCharWidth;
    if (left < viewport.scrollLeft || right > viewport.scrollLeft + viewport.clientWidth) {
      viewport.scrollLeft = Math.max(0, left - viewport.clientWidth / 3);
    }
  }

  function updateSearchCount() {
    $("logSearchCount").textContent = search.log
      ? `${search.current + 1}/${search.count}${search.capped ? "?" : ""}`
      : "";
    $("logSearchCount").title = search.capped
      ? `More than ${SEARCH_LIMIT} matches: only the first ${SEARCH_LIMIT} are shown`
      : "";
  }

  function repaintLogWindow() {
    logFirst = logLast = -1;
    renderLogWindow();
  }

  // stepSearch commits the query if it changed and selects the next (+1) or
  // previous (-1) match, wrapping around.
  function stepSearch(direction) {
    if (!currentLog) {
      return;
    }
    const query = $("logSearchInput").value;
    if (!query) {
      clearMatches();
      updateSearchCount();
      repaintLogWindow();
      return;
    }
    if (query !== search.committed || search.log !== currentLog) {
      runSearch(query);
    }
    if (search.count) {
      const [first, last] = visibleLines();
      const line = search.current >= 0 ? search.lines[search.current] : -1;
      if (search.current >= 0 && line >= first && line < last) {
        search.current = (search.current + direction + search.count) % search.count;
      } else if (direction > 0) {
        const k = lowerBound(first);
        search.current = k < search.count ? k : 0;
      } else {
        const k = lowerBound(last) - 1;
        search.current = k >= 0 ? k : search.count - 1;
      }
      revealMatch(search.current);
    }
    updateSearchCount();
    repaintLogWindow();
  }

  // searchLogChanged re-runs an open, committed search on a newly shown log.
  function searchLogChanged() {
    if (search.open && search.committed) {
      runSearch(search.committed);
    } else {
      clearMatches();
    }
    updateSearchCount();
  }

  function openSearch() {
    if (!currentLog) {
      return;
    }
    search.open = true;
    $("logSearchBar").hidden = false;
    $("logSearchInput").focus();
    $("logSearchInput").select();
  }

  // closeSearch hides the overlay and drops the highlights; the query text
  // stays for the next opening.
  function closeSearch(refocus) {
    if (!search.open) {
      return;
    }
    search.open = false;
    $("logSearchBar").hidden = true;
    clearMatches();
    updateSearchCount();
    if (currentLog) {
      repaintLogWindow();
    }
    if (refocus) {
      $("logViewport").focus();
    }
  }

  $("logSearch").onclick = openSearch;
  $("logSearchNext").onclick = () => stepSearch(1);
  $("logSearchPrev").onclick = () => stepSearch(-1);
  $("logSearchClose").onclick = () => closeSearch(true);
  $("logSearchInput").addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      stepSearch(event.shiftKey ? -1 : 1);
    }
  });

  // Ctrl/Cmd+F opens the log search while a log is shown (the browser's own
  // find only sees the rendered rows). Esc closes the search, not the
  // dialog: cancelling the keydown suppresses the dialog's close request.
  window.addEventListener(
    "keydown",
    (event) => {
      if (!$("modal").open) {
        return;
      }
      if (
        (event.ctrlKey || event.metaKey) &&
        !event.altKey &&
        !event.shiftKey &&
        event.key.toLowerCase() === "f" &&
        currentLog
      ) {
        event.preventDefault();
        openSearch();
      } else if (event.key === "Escape" && search.open) {
        event.preventDefault();
        event.stopPropagation();
        closeSearch(true);
      }
    },
    true,
  );
  $("modal").addEventListener("cancel", (event) => {
    if (search.open) {
      event.preventDefault();
      closeSearch(true);
    }
  });

  $("logViewport").addEventListener("scroll", queueLogWindow, { passive: true });
  new ResizeObserver(queueLogWindow).observe($("logViewport"));

  $("logTop").onclick = () => {
    $("logViewport").scrollTop = 0;
    renderLogWindow();
  };

  $("logEnd").onclick = () => {
    $("logViewport").scrollTop = $("logViewport").scrollHeight;
    renderLogWindow();
  };

  $("logDownload").onclick = () => {
    const node = nodes[detailTarget];
    if (!node) {
      return;
    }
    const anchor = document.createElement("a");
    anchor.href = logURL(node, logKind);
    anchor.download = `${node.key.replace(/[^A-Za-z0-9._-]+/g, "_")}.${logKind}.log.json`;
    document.body.append(anchor);
    anchor.click();
    anchor.remove();
  };

  $("modal").addEventListener("close", () => {
    closeSearch(false);
    currentLogState = "";
    logRequest++;
    if (!pendingKey) {
      setHashTarget("");
    }
  });

  // ---------------------------------------------------------------------------
  // Snapshot polling: about every two seconds while the run is active (and
  // while no data exists yet), conditional on the ETag; stops once terminal.
  let etag = "";
  let pollTimer = 0;
  let polling = false;

  function schedulePoll(ms) {
    clearTimeout(pollTimer);
    pollTimer = setTimeout(poll, ms);
  }

  async function poll() {
    if (polling) {
      return;
    }
    polling = true;
    try {
      const response = await fetch(`api/v1/runs/${encodeURIComponent(runId)}`, {
        cache: "no-store",
        headers: etag ? { "If-None-Match": etag } : {},
      });
      if (response.status === 200) {
        const incoming = await response.json();
        etag = response.headers.get("ETag") || "";
        applySnapshot(incoming);
      } else if (response.status === 404 && !snapshot) {
        $("placeholder").classList.add("show");
      }
    } catch (error) {
      /* transient; keep polling */
    } finally {
      polling = false;
    }
    if (!(snapshot && snapshot.finished)) {
      schedulePoll(document.hidden ? 10000 : 2000);
    }
  }

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && runId && !(snapshot && snapshot.finished)) {
      schedulePoll(0);
    }
  });

  window.addEventListener("hashchange", () => {
    const { run, key } = parseHash();
    if (run !== runId) {
      location.reload();
      return;
    }
    if (!key) {
      if ($("modal").open) {
        $("modal").close();
      }
      return;
    }
    if (!openKey(key)) {
      pendingKey = snapshot && snapshot.finished ? "" : key;
      if ($("modal").open) {
        $("modal").close();
      }
    }
  });

  function start() {
    renderSummary();
    applyFilters();
    const fragment = parseHash();
    runId = fragment.run;
    pendingKey = fragment.key;
    if (!/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(runId)) {
      runId = "";
      $("placeholder").classList.add("show");
      return;
    }
    poll();
  }

  start();
})();
