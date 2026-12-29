#!/usr/bin/env node
// Supported SDK-only reader. It deliberately emits raw payloads; Go owns normalization.
import path from 'node:path';
import {fileURLToPath} from 'node:url';

const sessionPageSize = 100;
const maxSessions = 50000;

// Only these diagnostics are safe to persist in spool health.
class ReaderError extends Error {}

export const sessionID = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

export function parseArgs(argv) {
  const [command, id] = argv;
  if (command === 'list' && argv.length === 1) {
    return {command};
  }
  const dirFlag = argv.indexOf('--dir');
  const dir = dirFlag >= 0 ? argv[dirFlag + 1] : null;
  if (command !== 'read' || argv.length !== 4 || dirFlag !== 2 || !path.isAbsolute(dir ?? '') || !sessionID.test(id ?? '')) {
    throw new ReaderError('usage: claude-reader list | read SESSION_ID --dir ABSOLUTE_PATH');
  }
  return {command, id, dir: path.resolve(dir)};
}

export async function run(sdk, args) {
  if (args.command === 'list') {
    const sessions = [];
    for (let offset = 0; offset <= maxSessions; offset += sessionPageSize) {
      const page = await sdk.listSessions({limit: sessionPageSize, offset});
      if (sessions.length + page.length > maxSessions) break;
      sessions.push(...page);
      if (page.length < sessionPageSize) {
        return sessions
          .sort((a, b) => (b.lastModified ?? 0) - (a.lastModified ?? 0))
          .map((session) => ({
            id: session.sessionId,
            last_modified: session.lastModified ?? null,
            cwd: session.cwd,
          }));
      }
    }
    throw new ReaderError(`Claude session listing exceeds the ${maxSessions}-session safety limit`);
  }

  const info = await sdk.getSessionInfo(args.id, {dir: args.dir});
  if (!info || info.cwd !== args.dir) {
    throw new ReaderError('Claude session was not found in this workspace');
  }
  const messages = await sdk.getSessionMessages(args.id, {dir: args.dir, includeSystemMessages: true});
  return {info, messages};
}

if (import.meta.main ?? (process.argv[1] === fileURLToPath(import.meta.url))) {
  try {
    const args = parseArgs(process.argv.slice(2));
    const sdk = await import('@anthropic-ai/claude-agent-sdk');
    process.stdout.write(`${JSON.stringify(await run(sdk, args))}\n`);
  } catch (error) {
    if (error instanceof ReaderError) {
      process.stdout.write(JSON.stringify({error: error.message}));
    }
    process.stderr.write(`${error.message}\n`);
    process.exitCode = 2;
  }
}
