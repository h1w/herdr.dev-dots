"""Read recent structured Google errors from pre-router OpenCode v2 sessions.

No prompts or model responses are selected. Only the provider's 429 envelope
is handed to the Go parser, over a private pipe.
"""

import json
from pathlib import Path
import sqlite3
import sys


def errors(root, since):
    for folder in root.glob("run-*"):
        db = folder / "state" / "opencode-data" / "opencode.db"
        try:
            if not db.is_file() or db.resolve() != db:
                continue
            wal = db.with_suffix(".db-wal")
            if db.stat().st_mtime < since and (not wal.is_file() or wal.stat().st_mtime < since):
                continue
            metadata = folder / "meta.json"
            if metadata.is_symlink() or not metadata.is_file():
                continue
            meta = json.loads(metadata.read_bytes())
            if (meta["harness"] != "opencode" or meta.get("orchestrator")
                    or meta.get("google_router") or meta.get("edit_profile")
                    or not meta["account_id"].startswith("gai-")
                    or not meta["model"].startswith("google/")
                    or not meta.get("native_session_id")):
                continue
            conn = sqlite3.connect(db.as_uri() + "?mode=ro", uri=True, timeout=1)
            try:
                conn.execute("PRAGMA trusted_schema=OFF")
                conn.execute("PRAGMA query_only=ON")
                rows = conn.execute("""
                    SELECT time_updated, json_extract(data, '$.error.response.body')
                    FROM session_message
                    WHERE session_id=? AND type='assistant' AND time_updated>=?
                        AND json_extract(data, '$.model.providerID')='google'
                        AND json_extract(data, '$.model.id')=?
                        AND json_extract(data, '$.error.status')=429
                    ORDER BY time_updated DESC LIMIT 32
                """, (meta["native_session_id"], since * 1000, meta["model"][7:]))
                for at, body in rows:
                    if not isinstance(body, str) or len(body) > 65536:
                        continue
                    try:
                        response = json.loads(body)
                    except (ValueError, RecursionError):
                        continue
                    if isinstance(response, list) and len(response) == 1:
                        response = response[0]
                    if (not isinstance(response, dict) or not isinstance(response.get("error"), dict)
                            or response["error"].get("code") != 429
                            or response["error"].get("status") != "RESOURCE_EXHAUSTED"):
                        continue
                    yield {"id": meta["account_id"], "model": meta["model"], "at": at, "response": response}
            finally:
                conn.close()
        except (OSError, sqlite3.Error, KeyError, ValueError, TypeError, AttributeError):
            # Older OpenCode versions and incomplete sessions are not importable.
            continue


if __name__ == "__main__":
    for event in errors(Path(sys.argv[1]).resolve(), int(sys.argv[2])):
        print(json.dumps(event))
