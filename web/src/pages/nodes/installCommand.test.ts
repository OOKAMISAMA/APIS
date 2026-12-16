import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  buildManualUpgradeCommand,
  buildOfflineBinaryInstallCommand,
  buildOnlineInstallCommand,
  buildUninstallCommand,
  countActiveAdvancedInstallOptions,
  deriveEndpointsFromAgentOrigin,
  normalizeAgentServerUrl,
  posixShellQuote,
  resolveDefaultAgentServerUrl,
  validateAgentServerUrl,
  validateDownloadBaseUrl,
  validateInstallNodeName,
  validateOnlineInstallOptions,
  validatePosixUsername,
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
    assert.ok(
      offlineCmd.includes(
        "curl -fsSLO 'https://agent.example.com/downloads/apis-agent-linux-arm64'"
      )
    );
    assert.ok(
      offlineCmd.includes(
        "curl -fsSLO 'https://agent.example.com/downloads/SHA256SUMS'"
      )
    );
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
