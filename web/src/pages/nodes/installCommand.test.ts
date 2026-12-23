import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  buildManualUpgradeCommand,
  buildOfflineBinaryInstallCommand,
  buildOnlineInstallCommand,
  buildUninstallCommand,
  countActiveAdvancedInstallOptions,
  deriveEndpointsFromAgentOrigin,
  isRelaySelfLoop,
  normalizeAgentServerUrl,
  parseRelayListenAddr,
  posixShellQuote,
  resolveDefaultAgentServerUrl,
  validateAgentServerUrl,
  validateDownloadBaseUrl,
  validateInstallNodeName,
  validateOnlineInstallOptions,
  validatePosixUsername,
  validateRelayListenAddr,
  validateRelayMaxConnections,
} from "./installCommand.ts";

describe("Agent ingress URL normalization & default priority", () => {
  it("normalizes valid http/https origins and strips trailing slashes and default ports", () => {
    assert.equal(
      normalizeAgentServerUrl("  https://AGENT.Example.COM/  "),
      "https://agent.example.com"
    );
    assert.equal(
      normalizeAgentServerUrl("https://agent.example.com:443///"),
      "https://agent.example.com"
    );
    assert.equal(
      normalizeAgentServerUrl("https://agent.example.com:8443/"),
      "https://agent.example.com:8443"
    );
    assert.equal(
      normalizeAgentServerUrl("http://10.0.0.2:8080/"),
      "http://10.0.0.2:8080"
    );
    assert.equal(
      normalizeAgentServerUrl("http://10.0.0.2:80"),
      "http://10.0.0.2"
    );
    assert.equal(
      normalizeAgentServerUrl("https://[2001:DB8::1]:8443/"),
      "https://[2001:db8::1]:8443"
    );
    assert.equal(
      normalizeAgentServerUrl("https://[2001:db8::1]:443"),
      "https://[2001:db8::1]"
    );
  });

  it("rejects non-http(s) schemes, paths, queries, fragments, credentials, whitespace, and control chars", () => {
    const invalidCases = [
      "",
      "   ",
      "agent.example.com",
      "ftp://agent.example.com",
      "wss://agent.example.com",
      "javascript:alert(1)",
      "file:///etc/passwd",
      "https://",
      "https://agent.example.com/subpath",
      "https://agent.example.com?foo=bar",
      "https://agent.example.com#frag",
      "https://user:pass@agent.example.com",
      "https://agent.example.com\n; id",
      "https://agent.example.com\r\nid",
      "https://agent.example.com evil",
      "https://agent.example.com:",
      "https://agent.example.com:0",
      "https://agent.example.com:65536",
      "https://agent.example.com:abc",
      "https://foo'bar.example.com",
      "https://$(whoami).example.com",
      "https://-bad.example.com",
      "https://bad..example.com",
      "https://[not-ipv6]:8443",
    ];
    for (const raw of invalidCases) {
      const res = validateAgentServerUrl(raw);
      assert.equal(res.ok, false, `expected invalid URL to fail: ${JSON.stringify(raw)}`);
    }
    assert.deepEqual(validateAgentServerUrl("   ", { allowEmpty: true }), {
      ok: true,
      value: null,
    });
  });

  it("applies default priority: savedDefault > envDefault > browserOrigin", () => {
    assert.deepEqual(
      resolveDefaultAgentServerUrl({
        savedDefault: "https://saved.example.com/",
        envDefault: "https://env.example.com",
        browserOrigin: "https://panel.example.com",
      }),
      { url: "https://saved.example.com", source: "saved" }
    );

    assert.deepEqual(
      resolveDefaultAgentServerUrl({
        savedDefault: "",
        envDefault: "https://env.example.com:8443/",
        browserOrigin: "https://panel.example.com",
      }),
      { url: "https://env.example.com:8443", source: "env" }
    );

    assert.deepEqual(
      resolveDefaultAgentServerUrl({
        savedDefault: "",
        envDefault: "",
        browserOrigin: "https://panel.example.com/",
      }),
      { url: "https://panel.example.com", source: "browser" }
    );
  });

  it("derives offline server.url and server.addr consistently from origin", () => {
    assert.deepEqual(
      deriveEndpointsFromAgentOrigin("https://agent.example.com/"),
      {
        httpOrigin: "https://agent.example.com",
        serverUrl: "wss://agent.example.com/api/v1/agent/ws",
        serverAddr: "agent.example.com:443",
      }
    );
    assert.deepEqual(
      deriveEndpointsFromAgentOrigin("http://10.0.0.2:8080"),
      {
        httpOrigin: "http://10.0.0.2:8080",
        serverUrl: "ws://10.0.0.2:8080/api/v1/agent/ws",
        serverAddr: "10.0.0.2:8080",
      }
    );
    assert.deepEqual(
      deriveEndpointsFromAgentOrigin("https://[2001:db8::1]"),
      {
        httpOrigin: "https://[2001:db8::1]",
        serverUrl: "wss://[2001:db8::1]/api/v1/agent/ws",
        serverAddr: "[2001:db8::1]:443",
      }
    );
  });
});

describe("install-agent.sh command builder, default omission & dependencies", () => {
  it("keeps default command minimal by omitting default/unset optional flags", () => {
    const res = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com/",
      token: "tok_abc123",
      arch: "auto",
      name: "  ",
      tags: [],
      downloadBase: "",
      caFile: "",
      user: "",
      signingPubkey: "",
      allowHttp: false,
      skipSigVerify: false,
      skipSystemd: false,
    });
    assert.equal(res.ok, true);
    if (!res.ok) return;
    assert.equal(
      res.command,
      "curl -fsSL 'https://agent.example.com/install.sh' | sudo sh -s -- --server 'https://agent.example.com' --token 'tok_abc123'"
    );
    assert.equal(res.command.includes("--arch"), false);
    assert.equal(res.command.includes("--name"), false);
    assert.equal(res.command.includes("--tags"), false);
    assert.equal(res.command.includes("--download-base"), false);
    assert.equal(res.command.includes("--ca-file"), false);
    assert.equal(res.command.includes("--user"), false);
    assert.equal(res.command.includes("--signing-pubkey"), false);
    assert.equal(res.command.includes("--allow-http"), false);
    assert.equal(res.command.includes("--skip-sig-verify"), false);
    assert.equal(res.command.includes("--skip-systemd"), false);
  });

  it("appends all explicitly configured flags and adds outer curl --cacert when --ca-file is set", () => {
    const res = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com:8443",
      token: "tok_999",
      arch: "arm64",
      name: "edge-arm-01",
      tags: ["prod", "edge", "prod"],
      downloadBase: "https://mirror.example.com/apis/releases/",
      caFile: "/etc/ssl/certs/apis-ca.pem",
      user: "apis-agent",
      signingPubkey: "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=",
      allowHttp: false,
      skipSigVerify: false,
      skipSystemd: true,
    });
    assert.equal(res.ok, true);
    if (!res.ok) return;
    assert.equal(
      res.command,
      "curl -fsSL --cacert '/etc/ssl/certs/apis-ca.pem' 'https://agent.example.com:8443/install.sh' | sudo sh -s -- " +
        "--server 'https://agent.example.com:8443' " +
        "--token 'tok_999' " +
        "--arch 'arm64' " +
        "--name 'edge-arm-01' " +
        "--tags 'prod,edge' " +
        "--download-base 'https://mirror.example.com/apis/releases' " +
        "--ca-file '/etc/ssl/certs/apis-ca.pem' " +
        "--user 'apis-agent' " +
        "--signing-pubkey 'XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=' " +
        "--skip-systemd"
    );
  });

  it("enforces http:// -> --allow-http dependency and --skip-sig-verify vs --signing-pubkey mutual exclusion", () => {
    // Plaintext http:// server without --allow-http must be rejected.
    const blockedServer = buildOnlineInstallCommand({
      serverUrl: "http://10.0.0.2:8080",
      token: "tok_1",
      allowHttp: false,
    });
    assert.equal(blockedServer.ok, false);
    if (!blockedServer.ok) {
      assert.ok(blockedServer.fieldErrors.allowHttp);
    }

    // Plaintext http:// download-base without --allow-http must also be rejected.
    const blockedDl = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_1",
      downloadBase: "http://10.0.0.5/downloads",
      allowHttp: false,
    });
    assert.equal(blockedDl.ok, false);
    if (!blockedDl.ok) {
      assert.ok(blockedDl.fieldErrors.allowHttp);
    }

    // Enabling --allow-http allows http:// and appends --allow-http.
    const allowedHttp = buildOnlineInstallCommand({
      serverUrl: "http://10.0.0.2:8080",
      token: "tok_1",
      allowHttp: true,
    });
    assert.equal(allowedHttp.ok, true);
    if (allowedHttp.ok) {
      assert.ok(allowedHttp.command.includes("--allow-http"));
      assert.ok(
        allowedHttp.command.startsWith(
          "curl -fsSL 'http://10.0.0.2:8080/install.sh'"
        )
      );
    }

    // Mutual exclusion: when skipSigVerify=true, signingPubkey is omitted & not counted.
    const skipSig = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_1",
      skipSigVerify: true,
      signingPubkey: "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=",
    });
    assert.equal(skipSig.ok, true);
    if (skipSig.ok) {
      assert.ok(skipSig.command.includes("--skip-sig-verify"));
      assert.equal(skipSig.command.includes("--signing-pubkey"), false);
    }
    assert.equal(
      countActiveAdvancedInstallOptions({
        skipSigVerify: true,
        signingPubkey: "some-key",
      }),
      1
    );
  });

  it("validates --user, --name, and --download-base matching install-agent.sh rules", () => {
    assert.equal(validatePosixUsername("").ok, true);
    assert.equal(validatePosixUsername("apis-agent").ok, true);
    assert.equal(validatePosixUsername("_svc_01").ok, true);
    assert.equal(validatePosixUsername("root").ok, false);
    assert.equal(validatePosixUsername("Admin").ok, false);
    assert.equal(validatePosixUsername("user;id").ok, false);

    assert.equal(validateInstallNodeName("prod-web-01").ok, true);
    assert.equal(validateInstallNodeName("bad\nname").ok, false);
    assert.equal(validateInstallNodeName("bad\rname").ok, false);

    assert.equal(
      validateDownloadBaseUrl("https://github.com/OOKAMISAMA/APIS/releases/latest/download/").ok,
      true
    );
    assert.equal(validateDownloadBaseUrl("ftp://mirror.local/dl").ok, false);
    assert.equal(
      validateDownloadBaseUrl("https://mirror.local/dl?x=1").ok,
      false
    );
  });

  it("builds synced uninstall and offline binary download commands", () => {
    const un = buildUninstallCommand({
      serverUrl: "https://agent.example.com/",
      caFile: "/etc/ssl/my ca/root.pem",
    });
    assert.equal(un.ok, true);
    if (un.ok) {
      assert.equal(
        un.value,
        "curl -fsSL --cacert '/etc/ssl/my ca/root.pem' 'https://agent.example.com/install.sh' | sudo sh -s -- --uninstall"
      );
    }

    const offlineCmd = buildOfflineBinaryInstallCommand({
      serverUrl: "https://agent.example.com/",
      arch: "arm64",
    });
    // R-13: POSIX sh/dash compatible (set -eu, NO bash-only pipefail), isolated mktemp dir, no cwd fixed files, no exit-code-swallowing pipes.
    assert.ok(offlineCmd.includes("set -eu"));
    assert.equal(offlineCmd.includes("pipefail"), false);
    assert.ok(offlineCmd.includes('TMPDIR="$(mktemp -d)"'));
    assert.ok(offlineCmd.includes('trap \'rm -rf "$TMPDIR"\' EXIT'));
    assert.equal(offlineCmd.includes("./release-signing.pub.pem"), false);
    assert.equal(offlineCmd.includes("./SHA256SUMS.sig.bin"), false);
    assert.equal(offlineCmd.includes(" | "), false);
    assert.ok(
      offlineCmd.includes(
        `curl --proto '=https' --proto-redir '=https' -fsSL 'https://agent.example.com/downloads/apis-agent-linux-arm64' -o "$TMPDIR/apis-agent-linux-arm64"`
      )
    );
    assert.ok(
      offlineCmd.includes(
        `curl --proto '=https' --proto-redir '=https' -fsSL 'https://agent.example.com/downloads/SHA256SUMS' -o "$TMPDIR/SHA256SUMS"`
      )
    );
    assert.ok(
      offlineCmd.includes(
        `curl --proto '=https' --proto-redir '=https' -fsSL 'https://agent.example.com/downloads/SHA256SUMS.sig' -o "$TMPDIR/SHA256SUMS.sig"`
      )
    );
    assert.ok(offlineCmd.includes('openssl pkeyutl -verify -rawin -pubin -inkey "$TMPDIR/release-signing.pub.pem" -sigfile "$TMPDIR/SHA256SUMS.sig.bin" -in "$TMPDIR/SHA256SUMS"'));
    assert.ok(offlineCmd.includes('(cd "$TMPDIR" && sha256sum -c "$TMPDIR/SHA256SUMS.target")'));
    assert.equal(offlineCmd.includes("--ignore-missing"), false);
    // Every step must be chained with `&&` so any failure blocks `sudo install`.
    assert.ok(offlineCmd.includes('&& \\\n  sudo install -m 0755 "$TMPDIR/apis-agent-linux-arm64" /usr/local/bin/apis-agent'));
  });
});

describe("POSIX Shell single-quote escaping security boundaries", () => {
  it("escapes single quotes, command substitution, backticks, env expansion, and semicolons safely", () => {
    assert.equal(posixShellQuote("foo'bar"), "'foo'\\''bar'");
    assert.equal(posixShellQuote("$(whoami)"), "'$(whoami)'");
    assert.equal(posixShellQuote("`id`"), "'`id`'");
    assert.equal(posixShellQuote("$HOME"), "'$HOME'");
    assert.equal(posixShellQuote("a; id"), "'a; id'");
    assert.equal(posixShellQuote("a'$(id)`uname`; rm -rf /"), "'a'\\''$(id)`uname`; rm -rf /'");

    assert.throws(() => posixShellQuote("line1\nline2"));
    assert.throws(() => posixShellQuote("line1\rline2"));
    assert.throws(() => posixShellQuote("null\0byte"));
  });

  it("safely quotes adversarial special characters in --name, --tags, and --ca-file without shell breakouts", () => {
    const res = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_safe",
      name: "foo'bar $(whoami) `id` $HOME; id",
      tags: ["t'1", "$(id)", "$HOME", "a;b"],
      caFile: "/tmp/ca's $(id)/root.pem",
      signingPubkey: "/tmp/key`id`/$HOME.pub",
    });
    assert.equal(res.ok, true);
    if (!res.ok) return;

    assert.ok(
      res.command.includes(
        "--name 'foo'\\''bar $(whoami) `id` $HOME; id'"
      )
    );
    assert.ok(
      res.command.includes("--tags 't'\\''1,$(id),$HOME,a;b'")
    );
    assert.ok(
      res.command.includes("--cacert '/tmp/ca'\\''s $(id)/root.pem'")
    );
    assert.ok(
      res.command.includes("--ca-file '/tmp/ca'\\''s $(id)/root.pem'")
    );
    assert.ok(
      res.command.includes("--signing-pubkey '/tmp/key`id`/$HOME.pub'")
    );
    // Must remain a single-line command without any unquoted newline.
    assert.equal(res.command.includes("\n"), false);
    assert.equal(res.command.includes("\r"), false);
  });

  it("rejects newline injection attempts across all input fields", () => {
    const nameInj = validateOnlineInstallOptions({
      serverUrl: "https://agent.example.com",
      token: "tok_1",
      name: "ok\nrm -rf /",
    });
    assert.equal(nameInj.ok, false);

    const tagInj = validateOnlineInstallOptions({
      serverUrl: "https://agent.example.com",
      token: "tok_1",
      tags: ["prod\nid"],
    });
    assert.equal(tagInj.ok, false);

    const caInj = validateOnlineInstallOptions({
      serverUrl: "https://agent.example.com",
      token: "tok_1",
      caFile: "/etc/ca.pem\nid",
    });
    assert.equal(caInj.ok, false);

    const pubInj = validateOnlineInstallOptions({
      serverUrl: "https://agent.example.com",
      token: "tok_1",
      signingPubkey: "abc\nid",
    });
    assert.equal(pubInj.ok, false);

    const urlInj = validateOnlineInstallOptions({
      serverUrl: "https://agent.example.com\nid",
      token: "tok_1",
    });
    assert.equal(urlInj.ok, false);
  });
});

describe("buildManualUpgradeCommand (--upgrade-only)", () => {
  it("builds a concise HTTPS --upgrade-only command synced with resolved agent_server_url and no --token", () => {
    const resolved = resolveDefaultAgentServerUrl({
      savedDefault: "https://agent.example.com:443/",
      envDefault: "https://env.example.com",
      browserOrigin: "https://ui.example.com",
    });
    assert.equal(resolved.source, "saved");

    const res = buildManualUpgradeCommand({ serverUrl: resolved.url });
    assert.equal(res.ok, true);
    if (!res.ok) return;

    assert.equal(
      res.command,
      "curl -fsSL 'https://agent.example.com/install.sh' | sudo sh -s -- --upgrade-only --server 'https://agent.example.com'"
    );
    assert.equal(res.command.includes("--token"), false);
  });

  it("supports optional arch, caFile, downloadBase, signingPubkey, skipSystemd, and --allow-http gating", () => {
    const httpBlocked = buildManualUpgradeCommand({
      serverUrl: "http://10.0.0.10:8080",
      allowHttp: false,
    });
    assert.equal(httpBlocked.ok, false);

    const full = buildManualUpgradeCommand({
      serverUrl: "http://10.0.0.10:8080/",
      arch: "arm64",
      downloadBase: "https://mirror.internal/apis/v1.2.0/",
      caFile: "/etc/apis/my ca's.pem",
      signingPubkey: "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=",
      allowHttp: true,
      skipSystemd: true,
    });
    assert.equal(full.ok, true);
    if (!full.ok) return;

    assert.ok(full.command.includes("--cacert '/etc/apis/my ca'\\''s.pem'"));
    assert.ok(full.command.includes("--upgrade-only --server 'http://10.0.0.10:8080'"));
    assert.ok(full.command.includes("--arch 'arm64'"));
    assert.ok(full.command.includes("--download-base 'https://mirror.internal/apis/v1.2.0'"));
    assert.ok(full.command.includes("--ca-file '/etc/apis/my ca'\\''s.pem'"));
    assert.ok(full.command.includes("--signing-pubkey 'XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340='"));
    assert.ok(full.command.includes("--allow-http"));
    assert.ok(full.command.includes("--skip-systemd"));
    assert.equal(full.command.includes("\n"), false);
  });

  it("rejects newline injection and omits signingPubkey when skipSigVerify is true", () => {
    const bad = buildManualUpgradeCommand({
      serverUrl: "https://agent.example.com",
      caFile: "/tmp/ca.pem\nrm -rf /",
    });
    assert.equal(bad.ok, false);

    const skipSig = buildManualUpgradeCommand({
      serverUrl: "https://agent.example.com",
      skipSigVerify: true,
      signingPubkey: "ignored-key",
    });
    assert.equal(skipSig.ok, true);
    if (skipSig.ok) {
      assert.ok(skipSig.command.includes("--skip-sig-verify"));
      assert.equal(skipSig.command.includes("--signing-pubkey"), false);
    }
  });
});

describe("Online install Relay mode validation, warnings & command generation", () => {
  it("omits all --relay-* flags when relayEnabled is false and counts relay as 1 active option when enabled", () => {
    const off = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_relay_off",
      relayEnabled: false,
      relayListenAddr: "0.0.0.0:9443",
      relayMaxConnections: "9999",
    });
    assert.equal(off.ok, true);
    if (!off.ok) return;
    assert.equal(off.command.includes("--enable-relay"), false);
    assert.equal(off.command.includes("--relay-listen"), false);
    assert.equal(off.command.includes("--relay-max-connections"), false);

    assert.equal(countActiveAdvancedInstallOptions({ relayEnabled: false }), 0);
    assert.equal(countActiveAdvancedInstallOptions({ relayEnabled: true }), 1);
  });

  it("appends --enable-relay and --relay-listen, omitting default max_connections=32", () => {
    const defMax = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_relay_1",
      relayEnabled: true,
      relayListenAddr: "10.0.1.10:9443",
      relayMaxConnections: "32",
    });
    assert.equal(defMax.ok, true);
    if (!defMax.ok) return;
    assert.equal(
      defMax.command,
      "curl -fsSL 'https://agent.example.com/install.sh' | sudo sh -s -- " +
        "--server 'https://agent.example.com' --token 'tok_relay_1' " +
        "--enable-relay --relay-listen '10.0.1.10:9443'"
    );
    assert.equal(defMax.command.includes("--relay-max-connections"), false);

    const customMax = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_relay_2",
      relayEnabled: true,
      relayListenAddr: "[fe80::1%eth0]:9443",
      relayMaxConnections: "64",
    });
    assert.equal(customMax.ok, true);
    if (!customMax.ok) return;
    assert.ok(customMax.command.includes("--enable-relay"));
    assert.ok(customMax.command.includes("--relay-listen '[fe80::1%eth0]:9443'"));
    assert.ok(customMax.command.includes("--relay-max-connections '64'"));
  });

  it("accepts internal IPv4, CGNAT, link-local, ULA IPv6, and loopback addresses", () => {
    const validAddrs = [
      "10.0.1.10:9443",
      "172.16.0.1:9443",
      "172.31.255.254:1",
      "192.168.1.5:65535",
      "100.64.0.1:9443",
      "100.127.255.254:9443",
      "169.254.1.10:9443",
      "127.0.0.1:9443",
      "[::1]:9443",
      "[fc00::1]:9443",
      "[fd12:3456::1]:9443",
      "[fe80::1]:9443",
      "[fe80::1%eth0]:9443",
      "[::ffff:10.0.0.5]:9443",
      "[::ffff:192.168.1.1]:9443",
    ];
    for (const addr of validAddrs) {
      assert.equal(
        validateRelayListenAddr(addr),
        null,
        `expected valid internal relay addr: ${addr}`
      );
    }

    const lo4 = parseRelayListenAddr("127.0.0.1:9443");
    assert.equal(lo4.ok, true);
    if (lo4.ok) assert.equal(lo4.value.isLoopback, true);

    const lo6 = parseRelayListenAddr("[::1]:9443");
    assert.equal(lo6.ok, true);
    if (lo6.ok) assert.equal(lo6.value.isLoopback, true);
  });

  it("rejects wildcard, public IP, IPv4-mapped bypasses, multicast/broadcast, hostnames, bad zones, bad ports, and newline injections", () => {
    const invalidAddrs = [
      "",
      "   ",
      "0.0.0.0:9443",
      "[::]:9443",
      "[::0]:9443",
      "[0:0:0:0:0:0:0:0]:9443",
      "*:9443",
      "[::%eth0]:9443",
      "[::ffff:0.0.0.0]:9443",
      "[::ffff:0:0]:9443",
      "[::ffff:8.8.8.8]:9443",
      "[::ffff:808:808]:9443",
      "[::ffff:10.0.0.5%eth0]:9443",
      "[fd00::1%eth0]:9443",
      "1.2.3.4:9443",
      "8.8.8.8:9443",
      "100.63.255.254:9443",
      "100.128.0.1:9443",
      "224.0.0.1:9443",
      "255.255.255.255:9443",
      "[ff02::1]:9443",
      "[2001:db8::1]:9443",
      "gw.local:9443",
      "localhost:9443",
      "10.0.0.1:0",
      "10.0.0.1:65536",
      "10.0.0.1:09443",
      "010.0.0.1:9443",
      "[10.0.0.1]:9443",
      "10.0.0.1:9443\n; id",
      "10.0.0.1:9443 evil",
      "10.0.0.1 :9443",
      "10.0.0.1/9443",
    ];
    for (const addr of invalidAddrs) {
      assert.notEqual(
        validateRelayListenAddr(addr),
        null,
        `expected invalid relay addr to be rejected: ${JSON.stringify(addr)}`
      );
    }

    // Surrounding spaces trim cleanly (matching validateAgentServerUrl UX), while CR/LF are rejected.
    const trimmed = parseRelayListenAddr("  10.0.1.10:9443  ");
    assert.equal(trimmed.ok, true);
    if (trimmed.ok) assert.equal(trimmed.value.normalized, "10.0.1.10:9443");
  });

  it("rejects self-loop relay listen_addr matching server.addr and validates max_connections bounds", () => {
    assert.equal(isRelaySelfLoop("10.0.0.5:8443", "10.0.0.5:8443"), true);
    assert.equal(isRelaySelfLoop("[::ffff:10.0.0.5]:8443", "10.0.0.5:8443"), true);
    assert.equal(isRelaySelfLoop("127.0.0.1:9443", "localhost:9443"), true);
    assert.equal(isRelaySelfLoop("[::1]:9443", "sub.localhost:9443"), true);
    assert.equal(isRelaySelfLoop("10.0.0.5:9443", "10.0.0.5:8443"), false);

    const selfLoopCmd = buildOnlineInstallCommand({
      serverUrl: "https://10.0.0.5:8443",
      token: "tok_loop",
      relayEnabled: true,
      relayListenAddr: "10.0.0.5:8443",
    });
    assert.equal(selfLoopCmd.ok, false);
    if (!selfLoopCmd.ok) {
      assert.ok(selfLoopCmd.fieldErrors.relayListenAddr);
    }

    assert.equal(validateRelayMaxConnections("").ok, true);
    assert.equal(validateRelayMaxConnections("1").ok, true);
    assert.equal(validateRelayMaxConnections("1024").ok, true);
    for (const bad of ["0", "-1", "1025", "032", "32.5", "abc", "32\n64"]) {
      assert.equal(
        validateRelayMaxConnections(bad).ok,
        false,
        `expected invalid max_connections to fail: ${JSON.stringify(bad)}`
      );
    }
  });

  it("emits loopback, plaintext HTTP, and non-root privileged port warnings and invalidates stale commands on edit", () => {
    const warned = validateOnlineInstallOptions(
      {
        serverUrl: "http://10.0.0.2:8080",
        token: "tok_warn",
        allowHttp: true,
        user: "apis-agent",
        relayEnabled: true,
        relayListenAddr: "127.0.0.1:443",
        relayMaxConnections: "32",
      },
      { requireToken: true }
    );
    assert.equal(warned.ok, true);
    assert.ok(warned.warnings.relayLoopback);
    assert.ok(warned.warnings.relayPlaintextHttp);
    assert.ok(warned.warnings.relayPrivilegedPortNonRoot);

    // Simulates editing a previously valid command into an invalid relay addr:
    // buildOnlineInstallCommand must fail cleanly so UI clears command & disables copy.
    const invalidated = buildOnlineInstallCommand({
      serverUrl: "https://agent.example.com",
      token: "tok_active",
      relayEnabled: true,
      relayListenAddr: "8.8.8.8:9443",
    });
    assert.equal(invalidated.ok, false);
    if (!invalidated.ok) {
      assert.ok(invalidated.fieldErrors.relayListenAddr);
    }

    // Manual --upgrade-only builder must never include relay flags.
    const upg = buildManualUpgradeCommand({
      serverUrl: "https://agent.example.com",
    });
    assert.equal(upg.ok, true);
    if (upg.ok) {
      assert.equal(upg.command.includes("--enable-relay"), false);
      assert.equal(upg.command.includes("--relay-listen"), false);
    }
  });

  it("offline binary install command uses printf '%s\\n' so Bash/sh never treats -----BEGIN as an option (R-13)", () => {
    const cmd = buildOfflineBinaryInstallCommand({
      serverUrl: "https://agent.example.com",
      arch: "amd64",
      signingPubkey: "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=",
    });

    // MUST NOT invoke `printf '-----BEGIN...` (triggers `printf: --: invalid option` in Bash/sh).
    assert.equal(cmd.includes("printf '-----BEGIN"), false);
    assert.ok(
      cmd.includes(
        "printf '%s\\n' '-----BEGIN PUBLIC KEY-----' 'MCowBQYDK2VwAyEAXPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=' '-----END PUBLIC KEY-----'"
      ),
      `unexpected printf PEM snippet in offline command:\n${cmd}`
    );
  });
});
