#!/usr/bin/env python3
"""Temporary Horizon export service (runs on Render, next to Neon).

Serves the full database content as JSON lines so the migration can
pull it over HTTPS:
  GET /healthz                 -> {"ok": true}            (no auth)
  GET /tables                  -> [{schema, table, rows}] (auth)
  GET /columns?schema=<s>      -> column metadata          (auth)
  GET /export?table=<s.t>      -> one row_to_json per line (auth)

Auth: header X-Export-Token must match env EXPORT_TOKEN.
The database is reached via env DATABASE_URL. Read-only session.
"""
import hmac
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

import psycopg

TOKEN = os.environ.get("EXPORT_TOKEN", "")
DSN = os.environ.get("DATABASE_URL", "")

SCHEMAS = ("public", "backup_20261114_engagement")


def connect():
    conn = psycopg.connect(DSN, connect_timeout=30)
    conn.execute("SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY")
    return conn


def list_tables(conn):
    out = []
    with conn.cursor() as cur:
        cur.execute(
            "SELECT table_schema, table_name FROM information_schema.tables "
            "WHERE table_schema = ANY(%s) AND table_type = 'BASE TABLE' "
            "ORDER BY table_schema, table_name",
            (list(SCHEMAS),),
        )
        tables = cur.fetchall()
        for schema, table in tables:
            cur.execute(f'SELECT count(*) FROM "{schema}"."{table}"')
            out.append({"schema": schema, "table": table, "rows": cur.fetchone()[0]})
    return out


def list_columns(conn, schema):
    with conn.cursor() as cur:
        cur.execute(
            "SELECT table_name, column_name, ordinal_position, "
            "pg_catalog.format_type(a.atttypid, a.atttypmod) AS type, "
            "c.is_nullable, c.data_type, c.udt_name "
            "FROM information_schema.columns c "
            "JOIN pg_catalog.pg_attribute a "
            "  ON a.attname = c.column_name "
            "JOIN pg_catalog.pg_class cls ON cls.relname = c.table_name "
            "JOIN pg_catalog.pg_namespace nsp "
            "  ON nsp.oid = cls.relnamespace AND nsp.nspname = c.table_schema "
            "WHERE c.table_schema = %s ORDER BY table_name, ordinal_position",
            (schema,),
        )
        cols = [
            {"table": r[0], "column": r[1], "position": r[2], "type": r[3],
             "nullable": r[4], "data_type": r[5], "udt_name": r[6]}
            for r in cur.fetchall()
        ]
    return cols


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _json(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _authed(self):
        given = self.headers.get("X-Export-Token", "")
        return bool(TOKEN) and hmac.compare_digest(given, TOKEN)

    def do_GET(self):
        url = urlparse(self.path)
        if url.path == "/healthz":
            return self._json(200, {"ok": True})
        if not self._authed():
            return self._json(401, {"error": "unauthorized"})
        qs = parse_qs(url.query)
        try:
            if url.path == "/tables":
                with connect() as conn:
                    return self._json(200, list_tables(conn))
            if url.path == "/columns":
                schema = (qs.get("schema") or ["public"])[0]
                if schema not in SCHEMAS:
                    return self._json(400, {"error": "bad schema"})
                with connect() as conn:
                    return self._json(200, list_columns(conn, schema))
            if url.path == "/export":
                full = (qs.get("table") or [""])[0]
                if "." not in full:
                    return self._json(400, {"error": "table must be schema.name"})
                schema, table = full.split(".", 1)
                if schema not in SCHEMAS:
                    return self._json(400, {"error": "bad schema"})
                with connect() as conn:
                    with conn.cursor() as cur:
                        cur.execute(
                            "SELECT table_name FROM information_schema.tables "
                            "WHERE table_schema = %s AND table_name = %s",
                            (schema, table),
                        )
                        if not cur.fetchone():
                            return self._json(404, {"error": "no such table"})
                    self.send_response(200)
                    self.send_header("Content-Type", "application/x-ndjson")
                    self.end_headers()
                    with conn.cursor(name="export_cur") as cur:
                        cur.itersize = 200
                        cur.execute(
                            f'SELECT row_to_json(t)::text FROM (SELECT * FROM "{schema}"."{table}") t'
                        )
                        for (line,) in cur:
                            self.wfile.write(line.encode() + b"\n")
                    return
            return self._json(404, {"error": "not found"})
        except Exception as exc:  # keep internals out of the response
            return self._json(500, {"error": type(exc).__name__})


if __name__ == "__main__":
    port = int(os.environ.get("PORT", "10000"))
    ThreadingHTTPServer(("0.0.0.0", port), Handler).serve_forever()
