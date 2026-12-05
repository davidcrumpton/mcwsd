"use strict";
function str(v) {
  return typeof v === "string" ? v : v === void 0 || v === null ? "" : String(v);
}
function num(v, def) {
  if (typeof v === "number") {
    return isFinite(v) ? v : def;
  }
  if (typeof v === "string") {
    const s = v.trim();
    if (s !== "") {
      const n = Number(s);
      if (isFinite(n)) {
        return n;
      }
    }
  }
  return def;
}
function logInfo(msg) {
  host.log(2, msg);
}
function logWarn(msg) {
  host.log(1, msg);
}
const guestPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";
const hostnamePrefix = "wsd-";
const safeNameRE = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;
const ipv4RE = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/;
function apiURL() {
  return str(host.options["proxmox-api-url"]);
}
function nodeName() {
  return str(host.options["proxmox-node"]);
}
function tokenEnv() {
  return str(host.options["proxmox-token-env"]) || "PVE_API_TOKEN";
}
function apiToken() {
  return host.env(tokenEnv());
}
function insecureTLS() {
  return host.options["proxmox-insecure-tls"] === true;
}
function storage() {
  return str(host.options["proxmox-storage"]) || "local";
}
function ostemplate() {
  return str(host.options["proxmox-ostemplate"]);
}
function ostype() {
  return str(host.options["proxmox-ostype"]) || "debian";
}
const bridgeNameRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;
function bridge() {
  const value = str(host.options["proxmox-bridge"]) || "vmbr0";
  if (!bridgeNameRE.test(value)) {
    throw new Error("invalid proxmox bridge name " + JSON.stringify(value) + " (--proxmox-bridge)");
  }
  return value;
}
function ipAddress() {
  return str(host.options["proxmox-ip-address"]);
}
function gateway() {
  return str(host.options["proxmox-gateway"]);
}
function dnsServers() {
  return str(host.options["proxmox-dns-servers"]).split(",").map((s) => s.trim()).filter((s) => s !== "");
}
function memory() {
  return num(host.options["proxmox-memory"], 512);
}
function swap() {
  return num(host.options["proxmox-swap"], 512);
}
function cores() {
  return num(host.options["proxmox-cores"], 1);
}
function rootfsSize() {
  return num(host.options["proxmox-rootfs-size"], 8);
}
function sshKey() {
  return str(host.options["proxmox-ssh-key"]);
}
function sshPublicKeyPath() {
  const explicit = str(host.options["proxmox-ssh-public-key"]);
  return explicit !== "" ? explicit : sshKey() + ".pub";
}
function sshPort() {
  return num(host.options["proxmox-ssh-port"], 22);
}
function loginUser() {
  return str(host.options["proxmox-login-user"]) || "root";
}
function guestEscalation() {
  return str(host.options["proxmox-guest-escalation-command"]);
}
function ipBaseNetwork() {
  return str(host.options["ip-base-network"]);
}
function ipPoolSize() {
  return num(host.options["ip-pool-size"], 0);
}
function hasIPPool() {
  return ipBaseNetwork() !== "" && ipPoolSize() > 0;
}
function bootTimeoutMs() {
  return num(host.options["proxmox-boot-timeout"], 300) * 1e3;
}
function pollIntervalMs() {
  return num(host.options["proxmox-poll-interval"], 2) * 1e3;
}
function probeTimeoutSec() {
  return num(host.options["proxmox-ssh-probe-timeout"], 20);
}
function isIPv4(addr) {
  const m = ipv4RE.exec(addr);
  if (!m) return false;
  for (let i = 1; i <= 4; i++) {
    const n = parseInt(m[i], 10);
    if (n < 0 || n > 255) return false;
  }
  return true;
}
function isCIDR(addr) {
  const slash = addr.indexOf("/");
  if (slash < 0) return false;
  const ip = addr.slice(0, slash);
  const prefix = addr.slice(slash + 1);
  if (!/^\d{1,2}$/.test(prefix)) return false;
  const p = parseInt(prefix, 10);
  if (p < 0 || p > 32) return false;
  return isIPv4(ip);
}
function stripCIDR(addr) {
  const i = addr.indexOf("/");
  return i >= 0 ? addr.slice(0, i) : addr;
}
function ipv4ToInt(addr) {
  const p = addr.split(".");
  return (parseInt(p[0], 10) << 24 | parseInt(p[1], 10) << 16 | parseInt(p[2], 10) << 8 | parseInt(p[3], 10)) >>> 0;
}
function ipv4InCIDR(addr, cidr) {
  const slash = cidr.indexOf("/");
  if (slash < 0) {
    return false;
  }
  const bits = parseInt(cidr.slice(slash + 1), 10);
  const mask = bits === 0 ? 0 : 4294967295 << 32 - bits >>> 0;
  const net = ipv4ToInt(cidr.slice(0, slash));
  return (ipv4ToInt(addr) & mask) >>> 0 === (net & mask) >>> 0;
}
function declaredGuestNetworks() {
  const nets = [];
  if (hasIPPool()) {
    nets.push(ipBaseNetwork());
  }
  if (ipAddress() !== "") {
    nets.push(ipAddress());
  }
  return nets;
}
function validateGuestAddress(addr) {
  const ip = stripCIDR(addr);
  if (!isIPv4(ip)) {
    throw new Error("invalid container IPv4 address " + JSON.stringify(addr) + " (want address/prefix)");
  }
  const nets = declaredGuestNetworks();
  if (nets.length === 0) {
    throw new Error(
      "refusing the requested IPv4 address " + JSON.stringify(addr) + ": this plugin has no --ip-base-network or --proxmox-ip-address to authorise it against, so a per-workspace address cannot be verified (omit ip4_address to use DHCP, or configure the pool)"
    );
  }
  for (const net of nets) {
    if (ipv4InCIDR(ip, net)) {
      return;
    }
  }
  throw new Error(
    "refusing the requested IPv4 address " + JSON.stringify(addr) + ": it is outside every declared network (" + nets.join(", ") + "); a workspace may only name an address from the operator's pool"
  );
}
function validateWorkspaceID(id) {
  if (str(id).trim() === "") {
    throw new Error("workspace id is required");
  }
  if (id.indexOf("..") !== -1 || id.indexOf("/") !== -1 || id.indexOf("\\") !== -1 || !safeNameRE.test(id)) {
    throw new Error("invalid workspace id " + JSON.stringify(id));
  }
}
function requireInstanceID(id) {
  const value = str(id).trim();
  if (value === "") {
    throw new Error("proxmox-lxc requires core to provide a non-empty instance_id (host-visible names are derived from it, not from the workspace id)");
  }
  if (value.indexOf("..") !== -1 || value.indexOf("/") !== -1 || value.indexOf("\\") !== -1 || !safeNameRE.test(value)) {
    throw new Error("invalid instance id " + JSON.stringify(value));
  }
  return value;
}
const vmidRE = /^[1-9][0-9]{2,8}$/;
function validateVMID(vmid) {
  if (!vmidRE.test(vmid)) {
    throw new Error("invalid proxmox VMID " + JSON.stringify(vmid));
  }
}
const upidRE = /^UPID:[A-Za-z0-9_.@!:-]+$/;
function validateUPID(upid) {
  if (!upidRE.test(upid)) {
    throw new Error("invalid proxmox task id " + JSON.stringify(upid));
  }
}
function validateHostname(name) {
  if (str(name).trim() === "") {
    throw new Error("proxmox container name is required");
  }
  if (name.indexOf(hostnamePrefix) !== 0) {
    throw new Error("proxmox container name " + JSON.stringify(name) + " must start with " + JSON.stringify(hostnamePrefix));
  }
  if (name.indexOf("..") !== -1 || name.indexOf("/") !== -1 || name.indexOf("\\") !== -1 || !safeNameRE.test(name)) {
    throw new Error("invalid proxmox container name " + JSON.stringify(name));
  }
}
function validateConfig() {
  if (apiURL() === "") {
    throw new Error("proxmox API URL is required (-proxmox-api-url)");
  }
  if (nodeName() === "") {
    throw new Error("proxmox node name is required (-proxmox-node)");
  }
  if (!nodeNameRE.test(nodeName())) {
    throw new Error("invalid proxmox node name " + JSON.stringify(nodeName()));
  }
  if (ostemplate() === "") {
    throw new Error("proxmox OS template is required (-proxmox-ostemplate)");
  }
  const base = ipBaseNetwork();
  const size = ipPoolSize();
  if (base === "" !== (size === 0)) {
    throw new Error("ip-base-network and ip-pool-size must be set together");
  }
  if (base !== "" && !isCIDR(base)) {
    throw new Error("invalid ip-base-network " + JSON.stringify(base));
  }
  if (size < 0) {
    throw new Error("ip-pool-size must be positive, got " + size);
  }
  if (ipAddress() !== "" && !isCIDR(ipAddress())) {
    throw new Error("proxmox-ip-address must be a CIDR address (address/prefix), got " + JSON.stringify(ipAddress()));
  }
  if (gateway() !== "" && !isIPv4(gateway())) {
    throw new Error("invalid proxmox gateway " + JSON.stringify(gateway()));
  }
  bridge();
  for (const server of dnsServers()) {
    if (!isIPv4(server)) {
      throw new Error("invalid proxmox DNS server IP " + JSON.stringify(server));
    }
  }
}
function apiBase() {
  return apiURL().replace(/\/+$/, "") + "/api2/json";
}
const nodeNameRE = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/;
function seg(v) {
  return encodeURIComponent(v);
}
function apiPath(tail) {
  return "/nodes/" + seg(nodeName()) + tail;
}
function apiRequest(method, path, form, quiet) {
  if (!quiet) {
    logInfo("proxmox-api " + method + " " + path);
  }
  const encoded = host.url.buildQuery(form);
  const headers = { Authorization: "PVEAPIToken=" + apiToken() };
  let url = apiBase() + path;
  let body = "";
  if (method === "GET" || method === "DELETE") {
    if (encoded !== "") {
      url += "?" + encoded;
    }
  } else if (encoded !== "") {
    headers["Content-Type"] = "application/x-www-form-urlencoded";
    body = encoded;
  }
  let res;
  try {
    res = host.http.request({
      url,
      method,
      headers,
      body,
      // Bound every API call so a hung connection cannot block a provision
      // indefinitely. All API responses are small JSON returned within
      // seconds; 30s matches the curl --max-time this replaced.
      timeout_seconds: 30,
      insecure_tls: insecureTLS()
    });
  } catch (e) {
    const msg = "proxmox API " + method + " " + path + " failed: " + str(e.message);
    logWarn("proxmox-api " + method + " " + path + " failed: " + str(e.message));
    return { ok: false, status: 0, data: null, error: msg, absent: false };
  }
  const status = typeof res.status === "number" ? res.status : 0;
  const bodyText = str(res.body).trim();
  let parsed = null;
  let parsedOK = true;
  if (bodyText !== "") {
    try {
      parsed = JSON.parse(bodyText);
    } catch (e) {
      parsedOK = false;
    }
  }
  if (status >= 400) {
    const hasErrors = parsedOK && parsed && parsed.errors !== void 0 && parsed.errors !== null;
    const detail = hasErrors ? JSON.stringify(parsed.errors) : bodyText.slice(0, 200);
    const msg = "proxmox API " + method + " " + path + " returned HTTP " + status + (detail !== "" ? ": " + detail : "");
    logWarn("proxmox-api " + method + " " + path + " returned HTTP " + status + (detail !== "" ? ": " + detail : ""));
    return { ok: false, status, data: null, error: msg, absent: status === 404 };
  }
  if (!parsedOK) {
    const msg = "proxmox API " + method + " " + path + " returned non-JSON (HTTP " + status + "): " + bodyText.slice(0, 200);
    logWarn("proxmox-api " + method + " " + path + " returned non-JSON (HTTP " + status + "): " + bodyText.slice(0, 200));
    return { ok: false, status, data: null, error: msg, absent: false };
  }
  if (parsed && parsed.errors !== void 0 && parsed.errors !== null) {
    const msg = "proxmox API " + method + " " + path + " error: " + JSON.stringify(parsed.errors);
    logWarn("proxmox-api " + method + " " + path + " error: " + JSON.stringify(parsed.errors));
    return { ok: false, status, data: null, error: msg, absent: false };
  }
  const data = parsed && parsed.data !== void 0 ? parsed.data : parsed;
  return { ok: true, status, data, error: "", absent: false };
}
function apiCall(method, path, form, quiet) {
  const res = apiRequest(method, path, form, quiet);
  if (!res.ok) {
    throw new Error(res.error);
  }
  return res.data;
}
function apiCallLenient(method, path, form) {
  const res = apiRequest(method, path, form, true);
  return res.ok ? res.data : null;
}
function apiTry(method, path, form) {
  return apiRequest(method, path, form, true);
}
function listContainers() {
  const res = apiTry("GET", apiPath("/lxc"), []);
  if (!res.ok) {
    return { known: false, vmids: {}, reason: res.error };
  }
  if (!Array.isArray(res.data)) {
    return { known: false, vmids: {}, reason: "the container list was not an array: " + JSON.stringify(res.data).slice(0, 120) };
  }
  const vmids = {};
  for (let i = 0; i < res.data.length; i++) {
    const vmid = str(res.data[i] && res.data[i].vmid);
    if (vmid !== "") {
      vmids[vmid] = true;
    }
  }
  return { known: true, vmids, reason: "" };
}
function workspaceVMID(workspaceID) {
  let h = 2166136261;
  for (let i = 0; i < workspaceID.length; i++) {
    h ^= workspaceID.charCodeAt(i);
    h = h * 16777619 >>> 0;
  }
  return 100 + h % 999999900;
}
function assertContainerIdentity(vmid, expectedHostname) {
  if (expectedHostname === "") {
    return;
  }
  const res = apiTry("GET", apiPath("/lxc/" + seg(vmid) + "/config"), []);
  if (res.ok) {
    const actual = res.data && res.data.hostname ? str(res.data.hostname) : "";
    if (actual === "") {
      throw new Error(
        "refusing to act on container " + vmid + ": the API returned its config without a hostname, so it cannot be matched to " + JSON.stringify(expectedHostname)
      );
    }
    if (actual !== expectedHostname) {
      throw new Error(
        "refusing to act on container " + vmid + ": it is " + JSON.stringify(actual) + ", expected " + JSON.stringify(expectedHostname) + " (VMID collision or stale mapping)"
      );
    }
    return;
  }
  const listing = listContainers();
  if (listing.known && !listing.vmids[vmid]) {
    return;
  }
  throw new Error(
    "cannot verify that container " + vmid + " is " + JSON.stringify(expectedHostname) + ": " + res.error + (listing.known ? " (the node's container list still contains it)" : " (and the container list could not be read either: " + listing.reason + ")")
  );
}
function containerNet0IP(cfg) {
  if (!cfg || typeof cfg.net0 !== "string") {
    return "";
  }
  const fields = str(cfg.net0).split(",");
  for (const field of fields) {
    const eq = field.indexOf("=");
    if (eq < 0) {
      continue;
    }
    if (field.slice(0, eq).trim() !== "ip") {
      continue;
    }
    const value = field.slice(eq + 1).trim();
    if (value === "" || value === "dhcp" || value === "manual") {
      return "";
    }
    return stripCIDR(value);
  }
  return "";
}
function assertContainerAddress(vmid, ip) {
  if (ip === "") {
    return;
  }
  const cfg = apiCallLenient("GET", apiPath("/lxc/" + seg(vmid) + "/config"), []);
  const declared = containerNet0IP(cfg);
  if (declared === "") {
    return;
  }
  if (declared !== ip) {
    throw new Error(
      "refusing to use container " + vmid + " at " + ip + ": Proxmox has its net0 address as " + JSON.stringify(declared) + " (VMID collision or stale mapping)"
    );
  }
}
function vmidFromHostname(hostname) {
  return String(workspaceVMID(hostname.replace(/^wsd-/, "")));
}
function containerStatus(vmid) {
  const res = apiTry("GET", apiPath("/lxc/" + seg(vmid) + "/status/current"), []);
  return res.ok && res.data && res.data.status ? str(res.data.status) : "";
}
function taskLogTail(upid, lines) {
  validateUPID(upid);
  const data = apiCallLenient("GET", apiPath("/tasks/" + upid + "/log"), []);
  if (!data || !Array.isArray(data) || data.length === 0) {
    return "";
  }
  const last = data.slice(-lines);
  const texts = [];
  for (let i = 0; i < last.length; i++) {
    const t = str(last[i] && last[i].t).trim();
    if (t !== "") {
      texts.push(t);
    }
  }
  return texts.join(" | ");
}
function waitingWarn(lastWarn, what) {
  const now = Date.now();
  if (now - lastWarn >= 15e3) {
    logWarn("proxmox: still waiting for " + what);
    return now;
  }
  return lastWarn;
}
function waitForTask(upid) {
  validateUPID(upid);
  const deadline = Date.now() + bootTimeoutMs();
  let lastWarn = Date.now();
  for (; ; ) {
    const data = apiCall("GET", apiPath("/tasks/" + upid + "/status"), [], true);
    if (data && data.status === "stopped") {
      const exit = str(data.exitstatus);
      if (exit !== "" && exit !== "OK" && exit !== "WARNINGS") {
        const tail = taskLogTail(upid, 5);
        throw new Error("proxmox task " + upid + " failed: " + exit + (tail !== "" ? " (log: " + tail + ")" : ""));
      }
      if (exit === "WARNINGS") {
        logWarn("proxmox: task " + upid + " completed with warnings (see container task log)");
      }
      return;
    }
    if (Date.now() > deadline) {
      const tail = taskLogTail(upid, 5);
      throw new Error("timed out waiting for proxmox task " + upid + (tail !== "" ? " (last log: " + tail + ")" : ""));
    }
    const now = Date.now();
    if (now - lastWarn >= 15e3) {
      const tail = taskLogTail(upid, 3);
      logWarn("proxmox: task " + upid + " still running" + (tail !== "" ? ": " + tail : ""));
      lastWarn = now;
    }
    host.sleep(pollIntervalMs());
  }
}
function waitForRunning(vmid) {
  const deadline = Date.now() + bootTimeoutMs();
  let lastWarn = Date.now();
  for (; ; ) {
    const res = apiTry("GET", apiPath("/lxc/" + seg(vmid) + "/status/current"), []);
    if (res.ok) {
      const status = res.data && res.data.status ? str(res.data.status) : "";
      if (status === "running") {
        return;
      }
    } else if (!res.absent) {
      throw new Error("failed to query container " + vmid + " status: " + res.error);
    }
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for container " + vmid + " to become running");
    }
    lastWarn = waitingWarn(lastWarn, "container " + vmid + " to run");
    host.sleep(pollIntervalMs());
  }
}
function firstIPv4(ifaces) {
  for (let i = 0; i < ifaces.length; i++) {
    const iface = ifaces[i];
    if (!iface) continue;
    const inet = stripCIDR(str(iface.inet));
    if (inet !== "" && isIPv4(inet) && inet.indexOf("127.") !== 0) {
      return inet;
    }
    const addrs = iface["ip-addresses"];
    if (Array.isArray(addrs)) {
      for (let j = 0; j < addrs.length; j++) {
        const ip = stripCIDR(str(addrs[j] && addrs[j]["ip-address"]));
        if (ip !== "" && isIPv4(ip) && ip.indexOf("127.") !== 0) {
          return ip;
        }
      }
    }
  }
  return "";
}
function getContainerIP(vmid, fallback) {
  if (fallback !== "") {
    return fallback;
  }
  const deadline = Date.now() + bootTimeoutMs();
  let lastWarn = Date.now();
  for (; ; ) {
    const raw = apiCallLenient("GET", apiPath("/lxc/" + seg(vmid) + "/interfaces"), []);
    const ifaces = Array.isArray(raw) ? raw : [];
    const ip = firstIPv4(ifaces);
    if (ip !== "") {
      return ip;
    }
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for container " + vmid + " to obtain an IPv4 address (interfaces: " + JSON.stringify(raw) + ")");
    }
    const now = Date.now();
    if (now - lastWarn >= 15e3) {
      logWarn("proxmox: still waiting for container " + vmid + " IPv4 (interfaces: " + JSON.stringify(raw) + ")");
      lastWarn = now;
    }
    host.sleep(pollIntervalMs());
  }
}
function quoteArg(arg) {
  if (arg === "") {
    return "''";
  }
  if (!/[\s"'\\$&|;<>()*?[\]{}!#~`]/.test(arg)) {
    return arg;
  }
  return "'" + arg.replace(/'/g, "'\\''") + "'";
}
function buildRemoteCommand(cmd, workDir, env) {
  let cmdStr = cmd.map((arg) => quoteArg(arg)).join(" ");
  if (env.length > 0) {
    cmdStr = env.map((assignment) => quoteArg(assignment)).join(" ") + " " + cmdStr;
  }
  if (workDir !== "") {
    cmdStr = "cd " + quoteArg(workDir) + " && " + cmdStr;
  }
  return cmdStr;
}
function remotePayload(escalation, cmd, workDir, env) {
  const inner = buildRemoteCommand(cmd, workDir, env);
  if (escalation !== "") {
    return escalation + " sh -c " + quoteArg(inner);
  }
  return inner;
}
function sshArgv(ip, port, user, keyPath, payload, connectTimeout) {
  const args = [
    "ssh",
    "-o",
    "StrictHostKeyChecking=no",
    "-o",
    "UserKnownHostsFile=/dev/null",
    "-o",
    "BatchMode=yes",
    "-o",
    "ConnectTimeout=" + connectTimeout,
    "-o",
    "LogLevel=ERROR"
  ];
  if (keyPath !== "") {
    args.push("-i", keyPath);
  }
  args.push("-p", String(port), user + "@" + ip, payload);
  return args;
}
function isFatalSSHProbeError(stderr) {
  const s = str(stderr).toLowerCase();
  return s.indexOf("permission denied (publickey") !== -1 || s.indexOf("permission denied (keyboard-interactive") !== -1 || s.indexOf("sudo:") !== -1 || s.indexOf("doas:") !== -1 || s.indexOf("operation not permitted") !== -1;
}
function handleFor(vmid, hostname, ip, workDir) {
  const user = loginUser();
  const privilege = user === "root" ? "root" : "user";
  const escalation = user === "root" ? "" : guestEscalation();
  return {
    native_id: hostname,
    work_dir: workDir,
    username: user,
    privilege,
    os: "linux",
    vmid,
    hostname,
    ip,
    port: sshPort(),
    key_path: sshKey(),
    escalation
  };
}
function waitForSSH(ip, expectedHostname) {
  const deadline = Date.now() + bootTimeoutMs();
  const port = sshPort();
  const user = loginUser();
  const key = sshKey();
  const escalation = user === "root" ? "" : guestEscalation();
  let lastWarn = Date.now();
  for (; ; ) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for TCP " + ip + ":" + port + " to open");
    }
    if (host.net.tcpProbe(ip, port, { timeoutMs: 3e3 }).open) {
      break;
    }
    lastWarn = waitingWarn(lastWarn, "TCP " + ip + ":" + port + " to open");
    host.sleep(2e3);
  }
  const probePayload = remotePayload(escalation, ["true"], "", ["PATH=" + guestPath]);
  const idPayload = remotePayload(escalation, ["hostname"], "", ["PATH=" + guestPath]);
  lastWarn = Date.now();
  for (; ; ) {
    if (Date.now() > deadline) {
      throw new Error("timed out waiting for SSH on " + ip + " to accept commands");
    }
    const res = host.run(sshArgv(ip, port, user, key, probePayload, probeTimeoutSec()));
    if (res.exit_code === 0) {
      verifyGuestIdentity(ip, port, user, key, idPayload, expectedHostname);
      return;
    }
    if (isFatalSSHProbeError(res.stderr)) {
      throw new Error("SSH to " + ip + " is reachable but the guest login/escalation is misconfigured: " + str(res.stderr).trim());
    }
    lastWarn = waitingWarn(lastWarn, "SSH on " + ip + " to accept commands");
    host.sleep(2e3);
  }
}
function verifyGuestIdentity(ip, port, user, key, idPayload, expected) {
  if (expected === "") {
    return;
  }
  const res = host.run(sshArgv(ip, port, user, key, idPayload, probeTimeoutSec()));
  if (res.exit_code !== 0) {
    throw new Error("could not verify the guest identity at " + ip + ": " + str(res.stderr).trim());
  }
  const actual = str(res.stdout).trim().split("\n")[0].trim();
  if (actual !== expected) {
    throw new Error(
      "guest at " + ip + " reports hostname " + JSON.stringify(actual) + ", expected " + JSON.stringify(expected) + "; refusing to use it"
    );
  }
}
function waitForContainerGone(vmid) {
  const deadline = Date.now() + bootTimeoutMs();
  let last = { known: false, vmids: {}, reason: "no attempt made" };
  for (; ; ) {
    last = listContainers();
    if (last.known && !last.vmids[vmid]) {
      return last;
    }
    if (Date.now() > deadline) {
      return last;
    }
    host.sleep(pollIntervalMs());
  }
}
function destroyVM(vmid, instanceID) {
  if (vmid === "") {
    return;
  }
  validateVMID(vmid);
  if (instanceID !== "") {
    assertContainerIdentity(vmid, hostnamePrefix + instanceID);
  }
  const stop = apiCallLenient("POST", apiPath("/lxc/" + seg(vmid) + "/status/stop"), []);
  if (typeof stop === "string" && stop !== "") {
    try {
      waitForTask(stop);
    } catch (e) {
      logWarn("proxmox: stop task for " + vmid + " did not complete cleanly, deleting anyway");
    }
  }
  const del = apiTry("DELETE", apiPath("/lxc/" + seg(vmid)), [
    ["force", "1"],
    ["purge", "1"],
    ["destroy-unreferenced-disks", "1"]
  ]);
  if (!del.ok && !del.absent) {
    throw new Error("failed to remove container " + vmid + ", so its address is not released: " + del.error);
  }
  const gone = waitForContainerGone(vmid);
  if (!gone.known) {
    throw new Error("container " + vmid + " may still exist: the container list could not be read after the delete (" + gone.reason + "); its address is not released");
  }
  if (gone.vmids[vmid]) {
    throw new Error("container " + vmid + " is still present after the delete; its address is not released");
  }
  if (instanceID !== "") {
    host.ipam.release(instanceID);
  }
}
const proxmoxLXCPlugin = {
  name: "proxmox-lxc",
  description: "Proxmox VE LXC containers, driven through the REST API and ssh(1)",
  version: "1.1.0",
  os: "linux",
  isolation: "container",
  binaries: ["ssh", "cat", "test"],
  // host.http may reach exactly the endpoint the operator configured: "$flag"
  // resolves to the host and port of that option's value, so changing
  // --proxmox-api-url changes the allow-list with it. No literal hostname is
  // baked in, and nothing else is reachable.
  http_domains: ["$proxmox-api-url"],
  // The PVE node normally presents a self-signed certificate on :8006. This
  // grants the capability; the request still asks for it per call, so the
  // operator's --proxmox-insecure-tls stays authoritative.
  http_insecure_tls: true,
  options: [
    {
      flag: "proxmox-api-url",
      type: "string",
      default: "",
      usage: "Base URL of the Proxmox VE API, e.g. https://pve.example:8006"
    },
    {
      flag: "proxmox-node",
      type: "string",
      default: "",
      usage: "Proxmox VE node name that containers are created on"
    },
    {
      flag: "proxmox-token-env",
      type: "string",
      default: "PVE_API_TOKEN",
      usage: "Environment variable holding the Proxmox API token (PVEAPIToken=user@realm!id=uuid)"
    },
    {
      flag: "proxmox-insecure-tls",
      type: "bool",
      default: "false",
      usage: "Accept the Proxmox VE TLS certificate without verifying it; only for self-signed certificates you control"
    },
    {
      flag: "proxmox-storage",
      type: "string",
      default: "local",
      usage: "Storage the container rootfs volume is allocated on"
    },
    {
      flag: "proxmox-ostemplate",
      type: "string",
      default: "",
      usage: "OS template or OCI image used to create containers, e.g. local:vztmpl/debian-12-standard_12.7-1_amd64.tar.zst"
    },
    {
      flag: "proxmox-ostype",
      type: "string",
      default: "debian",
      usage: "OS type used for in-container setup: debian, ubuntu, alpine, unmanaged, ..."
    },
    {
      flag: "proxmox-rootfs-size",
      type: "int",
      default: "8",
      usage: "Container rootfs size in GiB"
    },
    {
      flag: "proxmox-bridge",
      type: "string",
      default: "vmbr0",
      usage: "Bridge the container's net0 interface is attached to"
    },
    {
      flag: "proxmox-ip-address",
      type: "string",
      default: "",
      usage: "Static container IPv4 address in CIDR form, e.g. 192.168.1.50/24; empty uses DHCP"
    },
    {
      flag: "proxmox-gateway",
      type: "string",
      default: "",
      usage: "IPv4 default gateway for a static container address; empty uses the pool gateway"
    },
    {
      flag: "proxmox-dns-servers",
      type: "string",
      default: "",
      usage: "Comma-separated DNS server IPs; defaults to the host configuration"
    },
    {
      flag: "ip-base-network",
      type: "string",
      default: "",
      usage: "Base network in CIDR notation for automatic IP allocation, e.g. 192.168.1.200/24"
    },
    {
      flag: "ip-pool-size",
      type: "int",
      default: "0",
      usage: "Number of addresses to allocate from --ip-base-network"
    },
    {
      flag: "proxmox-memory",
      type: "int",
      default: "512",
      usage: "Container RAM in MB"
    },
    {
      flag: "proxmox-swap",
      type: "int",
      default: "512",
      usage: "Container swap in MB"
    },
    {
      flag: "proxmox-cores",
      type: "int",
      default: "1",
      usage: "Number of CPU cores assigned to the container"
    },
    {
      flag: "proxmox-ssh-key",
      type: "string",
      default: "/var/wsd/agent_ed25519",
      usage: "Host path to the SSH private key used to reach containers"
    },
    {
      flag: "proxmox-ssh-public-key",
      type: "string",
      default: "",
      usage: "Host path to the SSH public key injected via ssh-public-keys; empty derives <ssh-key>.pub"
    },
    {
      flag: "proxmox-ssh-port",
      type: "int",
      default: "22",
      usage: "Container SSH port"
    },
    {
      flag: "proxmox-login-user",
      type: "string",
      default: "root",
      usage: "Account the daemon SSHes in as; ssh-public-keys injects into root only"
    },
    {
      flag: "proxmox-guest-escalation-command",
      type: "string",
      default: "sudo",
      usage: "Privilege escalation command used inside the container for a non-root login user (ignored for root)"
    },
    {
      flag: "proxmox-boot-timeout",
      type: "duration",
      default: "5m",
      usage: "How long to wait for a freshly created container to accept SSH"
    },
    {
      flag: "proxmox-poll-interval",
      type: "duration",
      default: "2s",
      usage: "How often to poll task/status/IP readiness while provisioning"
    },
    {
      flag: "proxmox-ssh-probe-timeout",
      type: "duration",
      default: "20s",
      usage: "Bound on a single SSH readiness probe while waiting for a container to boot"
    }
  ],
  init() {
    if (insecureTLS()) {
      logWarn("proxmox: TLS certificate verification is DISABLED (-proxmox-insecure-tls); the API token is exposed to any host that can impersonate " + apiURL());
    }
    apiCall("GET", apiPath("/status"), []);
  },
  validate() {
    validateConfig();
    if (apiToken() === "") {
      throw new Error("proxmox API token not found in environment variable " + tokenEnv() + " (set PVEAPIToken=...)");
    }
    const key = sshKey();
    if (key === "") {
      throw new Error("proxmox SSH private key path is required (-proxmox-ssh-key)");
    }
    if (host.run(["test", "-r", key]).exit_code !== 0) {
      throw new Error("proxmox SSH private key " + key + " is not readable");
    }
    const pub = sshPublicKeyPath();
    if (pub === "") {
      throw new Error("proxmox SSH public key path is required (-proxmox-ssh-public-key)");
    }
    if (host.run(["test", "-r", pub]).exit_code !== 0) {
      throw new Error("proxmox SSH public key " + pub + " is not readable");
    }
  },
  provision(spec) {
    validateConfig();
    const workspaceID = str(spec.workspace_id);
    validateWorkspaceID(workspaceID);
    const instanceID = requireInstanceID(spec.instance_id);
    const specIP4 = str(spec.ip4_address);
    let ip4 = specIP4 !== "" ? specIP4 : ipAddress();
    let gw = gateway();
    if (ip4 !== "" && !isCIDR(ip4)) {
      throw new Error("invalid container IPv4 address " + JSON.stringify(ip4) + " (want address/prefix)");
    }
    if (specIP4 !== "") {
      validateGuestAddress(specIP4);
    }
    if (gw !== "" && !isIPv4(gw)) {
      throw new Error("invalid container gateway " + JSON.stringify(gw));
    }
    const hostname = hostnamePrefix + instanceID;
    validateHostname(hostname);
    const vmid = String(workspaceVMID(instanceID));
    try {
      if (ip4 === "" && hasIPPool()) {
        ip4 = host.ipam.allocate(instanceID);
        if (gw === "") {
          gw = host.ipam.gateway();
        }
        if (!isCIDR(ip4)) {
          throw new Error("invalid container IPv4 address " + JSON.stringify(ip4) + " (want address/prefix)");
        }
      }
      let net0 = "name=eth0,bridge=" + bridge();
      if (ip4 !== "") {
        net0 += ",ip=" + ip4;
        if (gw !== "") {
          net0 += ",gw=" + gw;
        }
      } else {
        net0 += ",ip=dhcp";
      }
      const pubkey = readPublicKey();
      logInfo("proxmox: provisioning " + hostname + " on node " + nodeName() + " (net0=" + net0 + ")");
      logInfo("proxmox: using VMID " + vmid + " for " + hostname);
      const form = [
        ["vmid", vmid],
        ["hostname", hostname],
        ["ostemplate", ostemplate()],
        ["ostype", ostype()],
        ["storage", storage()],
        ["rootfs", storage() + ":" + String(rootfsSize())],
        ["memory", String(memory())],
        ["swap", String(swap())],
        ["cores", String(cores())],
        ["net0", net0],
        ["ssh-public-keys", pubkey],
        ["unprivileged", "1"],
        ["features", "nesting=1"]
      ];
      const dns = dnsServers();
      if (dns.length > 0) {
        form.push(["nameserver", dns[0]]);
      }
      logInfo("proxmox: creating container " + vmid + " from " + ostemplate());
      const upid = apiCall("POST", apiPath("/lxc"), form);
      if (typeof upid !== "string" || upid === "") {
        throw new Error("proxmox create returned no task id");
      }
      logInfo("proxmox: create task " + upid);
      waitForTask(upid);
      logInfo("proxmox: starting container " + vmid);
      const startUpid = apiCall("POST", apiPath("/lxc/" + seg(vmid) + "/status/start"), []);
      if (typeof startUpid === "string" && startUpid !== "") {
        waitForTask(startUpid);
      }
      waitForRunning(vmid);
      logInfo("proxmox: container " + vmid + " is running");
      const ip = getContainerIP(vmid, ip4 === "" ? "" : stripCIDR(ip4));
      logInfo("proxmox: container " + vmid + " has address " + ip);
      assertContainerAddress(vmid, ip);
      waitForSSH(ip, hostname);
      logInfo("proxmox: container " + vmid + " (" + hostname + ") ready at " + ip);
      return handleFor(vmid, hostname, ip, spec.work_dir);
    } catch (e) {
      try {
        destroyVM(vmid, instanceID);
      } catch (cleanupErr) {
        host.log(3, "proxmox: rollback of container " + vmid + " (" + hostname + ") failed; it may be left behind: " + str(cleanupErr));
      }
      throw e;
    }
  },
  destroy(handle) {
    const hostname = str(handle.native_id);
    validateHostname(hostname);
    destroyVM(vmidFromHostname(hostname), hostname.replace(/^wsd-/, ""));
  },
  destroyByID(id) {
    const hostname = str(id);
    validateHostname(hostname);
    destroyVM(vmidFromHostname(hostname), hostname.replace(/^wsd-/, ""));
  },
  // There is deliberately no destroyWorkspaceByID: the container's hostname is
  // derived from instance_id, which is random and independent of the workspace
  // id, so it cannot be recomputed from a workspace id. Core reaches this
  // resource through the state file (destroy/destroyByID) and, for a leftover
  // with no state entry, through cleanupOrphans.
  recover(nativeID, workDir) {
    const hostname = str(nativeID);
    validateHostname(hostname);
    const vmid = vmidFromHostname(hostname);
    assertContainerIdentity(vmid, hostname);
    const status = containerStatus(vmid);
    if (status === "") {
      throw new Error("container " + hostname + " not found");
    }
    if (status !== "running") {
      apiCall("POST", apiPath("/lxc/" + seg(vmid) + "/status/start"), []);
      waitForRunning(vmid);
    }
    const ip = getContainerIP(vmid, "");
    if (hasIPPool() && ip !== "") {
      host.ipam.reserve(hostname.replace(/^wsd-/, ""), ip);
    }
    return handleFor(vmid, hostname, ip, workDir);
  },
  cleanupOrphans(keep) {
    const keepSet = {};
    for (const name of keep) {
      keepSet[name] = true;
    }
    const res = apiTry("GET", apiPath("/lxc"), []);
    if (!res.ok) {
      throw new Error("cannot list containers to find orphans: " + res.error);
    }
    const list = Array.isArray(res.data) ? res.data : [];
    let removed = 0;
    for (let i = 0; i < list.length; i++) {
      const entry = list[i];
      const hostname = str(entry && entry.name);
      if (hostname.indexOf(hostnamePrefix) !== 0 || keepSet[hostname]) {
        continue;
      }
      const vmid = str(entry && entry.vmid);
      try {
        destroyVM(vmid, hostname.replace(/^wsd-/, ""));
        removed++;
      } catch (e) {
        host.log(1, "cleanupOrphans failed for " + hostname + ": " + str(e));
      }
    }
    return removed;
  },
  execArgs(handle, cmd, workDir, env, _opts) {
    const fullEnv = ["PATH=" + guestPath].concat(env || []);
    const payload = remotePayload(str(handle.escalation), cmd, workDir, fullEnv);
    return sshArgv(str(handle.ip), num(handle.port, sshPort()), str(handle.username), str(handle.key_path), payload, 55);
  },
  bootstrapCmd() {
    const script = "apt-get update && apt-get install -y --no-install-recommends git ca-certificates && git config --system --add safe.directory '*'";
    return ["sh", "-c", script];
  }
};
function readPublicKey() {
  const res = host.run(["cat", sshPublicKeyPath()]);
  if (res.exit_code !== 0) {
    throw new Error("failed to read SSH public key " + sshPublicKeyPath() + ": " + res.stderr);
  }
  return str(res.stdout).trim();
}
module.exports = proxmoxLXCPlugin;
