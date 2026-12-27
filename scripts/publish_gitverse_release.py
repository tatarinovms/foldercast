#!/usr/bin/env python3
"""Публикация релиза GitVerse через публичный API.

Создаёт релиз по тегу (или использует существующий), заменяет вложения с теми
же именами и загружает новые файлы. Все сетевые операции повторяются: публичный
API GitVerse иногда обрывает ответ уже после выполнения операции
(«context canceled»), поэтому после ошибки состояние релиза перепроверяется,
а не считается, что операция не прошла.

Зависимостей нет — только стандартная библиотека Python 3.
"""

from __future__ import annotations

import argparse
import http.client
import json
import mimetypes
import os
import secrets
import sys
import time
import urllib.parse

API_HOST = os.environ.get("GITVERSE_API_HOST", "api.gitverse.ru")
ACCEPT = "application/vnd.gitverse.object+json;version=1"
MAX_ATTEMPTS = 5
TIMEOUT_SECONDS = 300


class ApiError(Exception):
    def __init__(self, message: str, status: int | None = None):
        super().__init__(message)
        self.status = status


def quote(value: str) -> str:
    return urllib.parse.quote(value, safe="")


def warn(message: str) -> None:
    print(f"⚠️  {message}", flush=True)


def sleep_backoff(attempt: int) -> None:
    time.sleep(min(2 ** (attempt - 1), 8))


def http_request(method: str, path: str, token: str, body: bytes = b"", content_type: str | None = None):
    headers = {
        "Accept": ACCEPT,
        "Connection": "close",
        "User-Agent": "foldercast-release-ci",
    }
    if token:
        headers["Authorization"] = "Bearer " + token
    if content_type:
        headers["Content-Type"] = content_type
    conn = http.client.HTTPSConnection(API_HOST, timeout=TIMEOUT_SECONDS)
    try:
        conn.request(method, path, body=body, headers=headers)
        response = conn.getresponse()
        data = response.read()
        return response.status, data
    except (OSError, http.client.HTTPException) as exc:
        raise ApiError(f"{method} {path}: сетевая ошибка: {exc}") from exc
    finally:
        conn.close()


def api_call(method: str, path: str, token: str, body: bytes = b"", content_type: str | None = None, expect_json: bool = True):
    status, data = http_request(method, path, token, body=body, content_type=content_type)
    if status // 100 != 2:
        snippet = data[:500].decode("utf-8", "replace")
        raise ApiError(f"{method} {path}: HTTP {status}: {snippet}", status=status)
    if not expect_json:
        return None
    try:
        return json.loads(data.decode("utf-8"))
    except ValueError as exc:
        raise ApiError(f"{method} {path}: некорректный JSON ответа: {exc}") from exc


def get_release(owner: str, repo: str, tag: str, token: str, attempts: int = MAX_ATTEMPTS):
    path = f"/repos/{quote(owner)}/{quote(repo)}/releases/tags/{quote(tag)}"
    last: ApiError | None = None
    for attempt in range(1, attempts + 1):
        try:
            return api_call("GET", path, token)
        except ApiError as exc:
            if exc.status == 404:
                return None
            last = exc
            warn(f"получение релиза {tag}: {exc}")
            if attempt < attempts:
                sleep_backoff(attempt)
    raise ApiError(f"не удалось получить релиз {tag}: {last}")


def ensure_release(owner: str, repo: str, tag: str, token: str, args):
    release = get_release(owner, repo, tag, token)
    if release is not None:
        print(f"Релиз {tag} уже существует (id {release['id']}), обновляю вложения.", flush=True)
        return release

    payload = {
        "tag_name": tag,
        "target_commitish": args.target,
        "name": args.title,
        "body": args.body,
        "draft": args.draft,
        "prerelease": args.prerelease,
    }
    body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    path = f"/repos/{quote(owner)}/{quote(repo)}/releases"
    last: ApiError | None = None
    for attempt in range(1, MAX_ATTEMPTS + 1):
        try:
            created = api_call("POST", path, token, body=body, content_type="application/json")
            if isinstance(created, dict) and created.get("id"):
                print(f"Релиз {tag} создан (id {created['id']}).", flush=True)
                return created
            raise ApiError("POST /releases: в ответе нет id релиза")
        except ApiError as exc:
            last = exc
            warn(f"создание релиза {tag}: {exc}")
        # Ответ мог потеряться, хотя релиз уже создан на сервере.
        for _ in range(4):
            time.sleep(1)
            try:
                release = get_release(owner, repo, tag, token, attempts=1)
            except ApiError:
                release = None
            if release is not None:
                print(f"Релиз {tag} создан (id {release['id']}).", flush=True)
                return release
        if attempt < MAX_ATTEMPTS:
            sleep_backoff(attempt)
    raise ApiError(f"не удалось создать релиз {tag}: {last}")


def build_multipart(filename: str, content: bytes):
    boundary = "foldercast-" + secrets.token_hex(16)
    content_type = mimetypes.guess_type(filename)[0] or "application/octet-stream"
    if filename.endswith((".tar.gz", ".tgz")):
        content_type = "application/gzip"
    head = "".join(
        [
            f"--{boundary}\r\n",
            f'Content-Disposition: form-data; name="attachment"; filename="{filename}"\r\n',
            f"Content-Type: {content_type}\r\n\r\n",
        ]
    ).encode("utf-8")
    tail = f"\r\n--{boundary}--\r\n".encode("utf-8")
    return boundary, head + content + tail


def remove_existing(owner: str, repo: str, tag: str, name: str, token: str):
    for attempt in range(1, MAX_ATTEMPTS + 1):
        release = get_release(owner, repo, tag, token)
        if release is None:
            raise ApiError(f"релиз {tag} не найден при удалении старых вложений")
        found = [a for a in release.get("assets") or [] if a.get("name") == name]
        if not found:
            return release
        failed = False
        for asset in found:
            path = f"/repos/{quote(owner)}/{quote(repo)}/releases/{release['id']}/assets/{asset['id']}"
            try:
                api_call("DELETE", path, token, expect_json=False)
                print(f"Удалено старое вложение «{name}» (id {asset.get('id')}).", flush=True)
            except ApiError as exc:
                if exc.status == 404:
                    continue
                failed = True
                warn(f"удаление старого вложения «{name}»: {exc}")
        if not failed:
            # Перепроверяем состояние на следующей итерации цикла.
            continue
        if attempt < MAX_ATTEMPTS:
            sleep_backoff(attempt)
    release = get_release(owner, repo, tag, token) or {}
    if any(a.get("name") == name for a in release.get("assets") or []):
        raise ApiError(f"не удалось удалить старое вложение «{name}»")
    return release


def upload_file(owner: str, repo: str, tag: str, path: str, token: str) -> None:
    name = os.path.basename(path)
    size = os.path.getsize(path)
    with open(path, "rb") as fh:
        content = fh.read()
    boundary, body = build_multipart(name, content)
    content_type = "multipart/form-data; boundary=" + boundary
    query = urllib.parse.urlencode({"name": name})

    release = remove_existing(owner, repo, tag, name, token)
    release_id = release["id"]
    upload_path = f"/repos/{quote(owner)}/{quote(repo)}/releases/{release_id}/assets?{query}"
    last: ApiError | None = None
    for attempt in range(1, MAX_ATTEMPTS + 1):
        try:
            attachment = api_call("POST", upload_path, token, body=body, content_type=content_type)
            asset_id = attachment.get("id") if isinstance(attachment, dict) else None
            print(f"Загружено вложение «{name}» ({size} байт, id {asset_id}).", flush=True)
            return
        except ApiError as exc:
            last = exc
            warn(f"загрузка «{name}»: {exc}")
        # Ответ мог потеряться, хотя сервер уже принял файл.
        try:
            current = get_release(owner, repo, tag, token, attempts=2)
        except ApiError as exc:
            warn(f"проверка вложения «{name}»: {exc}")
            current = None
        if current is not None:
            matched = [a for a in current.get("assets") or [] if a.get("name") == name]
            if len(matched) == 1 and matched[0].get("size") == size:
                print(f"Вложение «{name}» уже на месте после обрыва ответа ({size} байт).", flush=True)
                return
            if matched:
                release = remove_existing(owner, repo, tag, name, token)
                release_id = release["id"]
                upload_path = f"/repos/{quote(owner)}/{quote(repo)}/releases/{release_id}/assets?{query}"
        if attempt < MAX_ATTEMPTS:
            sleep_backoff(attempt)
    raise ApiError(f"не удалось загрузить «{name}» за {MAX_ATTEMPTS} попыток: {last}")


def verify_assets(owner: str, repo: str, tag: str, token: str, paths: list[str]) -> None:
    release = get_release(owner, repo, tag, token) or {}
    assets = {a.get("name"): a for a in release.get("assets") or []}
    problems = []
    expected = {}
    for path in paths:
        name = os.path.basename(path)
        expected[name] = os.path.getsize(path)
        asset = assets.get(name)
        if asset is None:
            problems.append(f"нет вложения «{name}»")
        elif asset.get("size") != expected[name]:
            problems.append(f"«{name}»: размер {asset.get('size')}, ожидался {expected[name]}")
    extra = sorted(set(assets) - set(expected))
    if extra:
        warn("лишние вложения в релизе: " + ", ".join(extra))
    if problems:
        raise ApiError("; ".join(problems))
    print(f"В релизе {tag} подтверждены все вложения: {len(paths)}.", flush=True)


def parse_args():
    parser = argparse.ArgumentParser(description="Публикация релиза GitVerse с повторами при сбоях API")
    parser.add_argument("--owner", required=True, help="Владелец репозитория")
    parser.add_argument("--repo", required=True, help="Имя репозитория")
    parser.add_argument("--tag", required=True, help="Тег релиза, например v0.1.0")
    parser.add_argument("--title", required=True, help="Заголовок релиза")
    parser.add_argument("--target", default="", help="Коммит для target_commitish (обычно SHA тега)")
    parser.add_argument("--body-file", required=True, help="Файл с описанием релиза")
    parser.add_argument("--draft", action="store_true", help="Создать релиз черновиком")
    parser.add_argument("--prerelease", action="store_true", help="Пометить релиз как предварительный")
    parser.add_argument("--file", action="append", dest="files", default=[], help="Файл для загрузки в релиз (можно несколько)")
    return parser.parse_args()


def main() -> int:
    args = parse_args()
    token = os.environ.get("RELEASE_API_KEY", "").strip()
    if not token:
        print("Ошибка: задайте GitVerse CI-секрет RELEASE_API_KEY с правом «Репозитории → Запись».", file=sys.stderr)
        return 2
    if not args.files:
        print("Ошибка: не переданы файлы для релиза (--file).", file=sys.stderr)
        return 2
    for path in args.files:
        if not os.path.isfile(path):
            print(f"Ошибка: файл не найден: {path}", file=sys.stderr)
            return 2
    if not args.title.strip():
        print("Ошибка: пустой заголовок релиза.", file=sys.stderr)
        return 2
    try:
        with open(args.body_file, encoding="utf-8") as fh:
            args.body = fh.read().strip()
    except OSError as exc:
        print(f"Ошибка: не удалось прочитать описание релиза: {exc}", file=sys.stderr)
        return 2

    try:
        ensure_release(args.owner, args.repo, args.tag, token, args)
        for path in args.files:
            upload_file(args.owner, args.repo, args.tag, path, token)
            time.sleep(0.5)
        verify_assets(args.owner, args.repo, args.tag, token, args.files)
    except ApiError as exc:
        print(f"Ошибка публикации релиза: {exc}", file=sys.stderr)
        return 1
    print(f"Релиз {args.tag} опубликован: {len(args.files)} вложений.", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
