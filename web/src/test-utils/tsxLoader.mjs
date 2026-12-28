import fs from "node:fs";
import moduleApi from "node:module";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import esbuild from "esbuild";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const WEB_SRC_DIR = path.resolve(__dirname, "..");

const TRY_EXTENSIONS = [".tsx", ".ts", ".jsx", ".js", ".mjs"];
const ASYNC_HOOKS_QUERY = "?apis-tsx-hooks=1";
const IS_ASYNC_HOOK_WORKER = import.meta.url.endsWith(ASYNC_HOOKS_QUERY);

function resolveFileCandidate(basePath) {
  if (fs.existsSync(basePath) && fs.statSync(basePath).isFile()) {
    return basePath;
  }
  for (const ext of TRY_EXTENSIONS) {
    const withExt = basePath + ext;
    if (fs.existsSync(withExt) && fs.statSync(withExt).isFile()) {
      return withExt;
    }
  }
  if (fs.existsSync(basePath) && fs.statSync(basePath).isDirectory()) {
    for (const ext of TRY_EXTENSIONS) {
      const idx = path.join(basePath, "index" + ext);
      if (fs.existsSync(idx) && fs.statSync(idx).isFile()) {
        return idx;
      }
    }
  }
  return null;
}

function resolveTsxSpecifier(specifier, parentURL) {
  if (specifier.startsWith("@/")) {
    const target = path.join(WEB_SRC_DIR, specifier.slice(2));
    const resolved = resolveFileCandidate(target);
    if (resolved) {
      return pathToFileURL(resolved).href;
    }
  }

  if (
    (specifier.startsWith("./") || specifier.startsWith("../")) &&
    parentURL &&
    parentURL.startsWith("file:")
  ) {
    const parentDir = path.dirname(fileURLToPath(parentURL));
    const candidate = path.resolve(parentDir, specifier);
    const resolved = resolveFileCandidate(candidate);
    if (resolved) {
      return pathToFileURL(resolved).href;
    }
  }

  return null;
}

function transformTsFile(url) {
  if (!url.startsWith("file:")) {
    return null;
  }
  const filename = fileURLToPath(url);
  const normalized = filename.replace(/\\/g, "/");
  if (normalized.includes("/node_modules/") || normalized.endsWith(".d.ts")) {
    return null;
  }

  let loader = null;
  if (normalized.endsWith(".tsx")) {
    loader = "tsx";
  } else if (normalized.endsWith(".ts")) {
    loader = "ts";
  }
  if (!loader) {
    return null;
  }

  const source = fs.readFileSync(filename, "utf8");
  const transformed = esbuild.transformSync(source, {
    loader,
    format: "esm",
    jsx: "automatic",
    target: "es2022",
    sourcefile: filename,
  });

  return {
    format: "module",
    source: transformed.code,
    shortCircuit: true,
  };
}

// Async module customization hooks used by `module.register(...)` (Node >= 20.6)
export async function resolve(specifier, context, nextResolve) {
  const resolvedUrl = resolveTsxSpecifier(specifier, context.parentURL);
  if (resolvedUrl) {
    return {
      url: resolvedUrl,
      shortCircuit: true,
    };
  }
  return nextResolve(specifier, context);
}

export async function load(url, context, nextLoad) {
  const transformed = transformTsFile(url);
  if (transformed) {
    return transformed;
  }
  return nextLoad(url, context);
}

if (!IS_ASYNC_HOOK_WORKER) {
  const forceAsync = process.env.APIS_TSX_LOADER_MODE === "async";

  if (!forceAsync && typeof moduleApi.registerHooks === "function") {
    // Fast synchronous hooks available in Node >= 22.15 / 23.5 / 24.x
    moduleApi.registerHooks({
      resolve(specifier, context, nextResolve) {
        const resolvedUrl = resolveTsxSpecifier(specifier, context.parentURL);
        if (resolvedUrl) {
          return {
            url: resolvedUrl,
            shortCircuit: true,
          };
        }
        return nextResolve(specifier, context);
      },
      load(url, context, nextLoad) {
        const transformed = transformTsFile(url);
        if (transformed) {
          return transformed;
        }
        return nextLoad(url, context);
      },
    });
  } else if (typeof moduleApi.register === "function") {
    // Cross-version fallback compatible with Node 20.6+ and early Node 22.x
    moduleApi.register(`./tsxLoader.mjs${ASYNC_HOOKS_QUERY}`, import.meta.url);
  } else {
    throw new Error(
      "[tsxLoader] Unsupported Node.js version: neither module.registerHooks nor module.register is available (requires Node >= 20.6)."
    );
  }
}
