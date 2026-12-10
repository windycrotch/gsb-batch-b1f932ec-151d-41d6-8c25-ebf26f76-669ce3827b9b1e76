"""Mini Cloud mode for the Python SDK.

A Project stays one encrypted file. Cloud mode moves that file between the
local machine and the Rizzbase Mini Cloud, nothing more: pull the file down,
work on it with the local engine exactly as before, then push it back. The
server only ever holds ciphertext, and every push carries the version the
writer started from, so a stale copy can never overwrite fresh work.

    from rizzbase import RizzbaseCloud

    cloud = RizzbaseCloud()  # reads RIZZBASE_CLOUD_API_KEY
    project = cloud.create_project("Field Notes")
    version = cloud.push(project.id, "field-notes.rizz", expected_version=1)
    version = cloud.pull(project.id, "field-notes.rizz")
"""

import json
import os
import pathlib
import tempfile
import urllib.error
import urllib.request

from .errors import ErrorCode, RizzbaseError

DEFAULT_CLOUD_URL = "https://api.rizzbase.tech"
_API_KEY_ENV = "RIZZBASE_CLOUD_API_KEY"
_CLOUD_URL_ENV = "RIZZBASE_CLOUD_URL"
# Cloudflare refuses the default urllib signature at the edge, so the SDK
# always introduces itself properly.
_USER_AGENT = "rizzbase-python/1.3.0"


class CloudProject:
    """One project record as the cloud knows it. The file itself stays local
    or in cloud storage; this is only the record."""

    def __init__(self, id, name, size_bytes, version, created_at, updated_at):
        self.id = id
        self.name = name
        self.size_bytes = size_bytes
        self.version = version
        self.created_at = created_at
        self.updated_at = updated_at

    @classmethod
    def from_api(cls, payload):
        return cls(
            id=payload["id"],
            name=payload["name"],
            size_bytes=payload["sizeBytes"],
            version=payload["version"],
            created_at=payload.get("createdAt"),
            updated_at=payload.get("updatedAt"),
        )

    def __eq__(self, other):
        if not isinstance(other, CloudProject):
            return NotImplemented
        return (
            self.id,
            self.name,
            self.size_bytes,
            self.version,
            self.created_at,
            self.updated_at,
        ) == (
            other.id,
            other.name,
            other.size_bytes,
            other.version,
            other.created_at,
            other.updated_at,
        )

    def __repr__(self):
        return (
            f"CloudProject(id={self.id!r}, name={self.name!r}, "
            f"size_bytes={self.size_bytes!r}, version={self.version!r})"
        )


class CloudKey:
    """One API key record. The plain key exists only on the object returned
    by create_key, in the moment it is created, and never again."""

    def __init__(self, id, name, created_at, api_key=None):
        self.id = id
        self.name = name
        self.created_at = created_at
        self.api_key = api_key

    def __repr__(self):
        return f"CloudKey(id={self.id!r}, name={self.name!r})"


class RizzbaseCloud:
    """Client for the Mini Cloud API. One client acts for one account, using
    one API key."""

    def __init__(self, api_key=None, base_url=None, timeout=60):
        key = api_key if api_key is not None else os.environ.get(_API_KEY_ENV)
        if not key:
            raise RizzbaseError(
                "No cloud API key. Pass api_key or set the "
                "RIZZBASE_CLOUD_API_KEY environment variable.",
                ErrorCode.MISSING_API_KEY,
            )
        url = base_url if base_url is not None else os.environ.get(_CLOUD_URL_ENV)
        self._base_url = (url or DEFAULT_CLOUD_URL).rstrip("/")
        self._api_key = key
        self._timeout = timeout

    # -- transport ---------------------------------------------------------

    def _request(self, method, path, body=None, headers=None, raw=False):
        request_headers = {"X-Api-Key": self._api_key, "User-Agent": _USER_AGENT}
        if headers:
            request_headers.update(headers)
        data = body
        if isinstance(body, (dict, list)):
            data = json.dumps(body).encode("utf-8")
            request_headers["content-type"] = "application/json"
        request = urllib.request.Request(
            self._base_url + path, data=data, headers=request_headers, method=method
        )
        try:
            with urllib.request.urlopen(request, timeout=self._timeout) as response:
                payload = response.read()
                if raw:
                    return payload, response.headers
                return json.loads(payload.decode("utf-8")), response.headers
        except urllib.error.HTTPError as error:
            raise self._to_error(error) from error
        except urllib.error.URLError as error:
            raise RizzbaseError(
                f"The cloud could not be reached: {error.reason}",
                ErrorCode.CLOUD_UNREACHABLE,
            ) from error

    @staticmethod
    def _to_error(error):
        raw = error.read()
        code = ErrorCode.CLOUD_HTTP_ERROR
        message = f"The cloud answered with status {error.code}."
        try:
            payload = json.loads(raw.decode("utf-8"))
            server_error = payload.get("error") or {}
            if server_error.get("code"):
                code = server_error["code"]
            if server_error.get("message"):
                message = server_error["message"]
        except (ValueError, UnicodeDecodeError, AttributeError):
            pass
        return RizzbaseError(message, code, context={"status": error.code})

    # -- projects ----------------------------------------------------------

    def list_projects(self):
        payload, _ = self._request("GET", "/projects")
        return [CloudProject.from_api(item) for item in payload["projects"]]

    def create_project(self, name):
        if not isinstance(name, str) or not name.strip():
            raise RizzbaseError(
                "A project name must be a non empty string.",
                ErrorCode.INVALID_ARGUMENT,
            )
        payload, _ = self._request("POST", "/projects", body={"name": name})
        return CloudProject.from_api(payload["project"])

    def pull(self, project_id, destination):
        """Download the encrypted project file to destination and return the
        version pulled. The write lands through a temp file in the same
        folder, so a failed pull never truncates a good local copy."""
        payload, headers = self._request(
            "GET", f"/projects/{project_id}/file", raw=True
        )
        version_header = headers.get("X-Project-Version")
        if version_header is None:
            raise RizzbaseError(
                "The cloud answered without a project version.",
                ErrorCode.CLOUD_HTTP_ERROR,
            )
        target = pathlib.Path(destination).expanduser()
        target.parent.mkdir(parents=True, exist_ok=True)
        handle, temp_name = tempfile.mkstemp(
            dir=str(target.parent), prefix=target.name + ".", suffix=".part"
        )
        try:
            with os.fdopen(handle, "wb") as stream:
                stream.write(payload)
            os.replace(temp_name, target)
        except BaseException:
            try:
                os.unlink(temp_name)
            except OSError:
                pass
            raise
        return int(version_header)

    def push(self, project_id, source, expected_version):
        """Upload the encrypted project file from source. expected_version is
        the version the work started from, normally the one pull returned.
        Returns the new version. A stale start raises VERSION_CONFLICT and
        nothing is written on the server."""
        if not isinstance(expected_version, int) or isinstance(expected_version, bool):
            raise RizzbaseError(
                "expected_version must be the integer version the work started from.",
                ErrorCode.INVALID_ARGUMENT,
            )
        path = pathlib.Path(source).expanduser()
        if not path.is_file():
            raise RizzbaseError(
                f"There is no file to push at {path}.",
                ErrorCode.FILE_NOT_FOUND,
            )
        payload, _ = self._request(
            "PUT",
            f"/projects/{project_id}/file",
            body=path.read_bytes(),
            headers={"X-Expected-Version": str(expected_version)},
        )
        return int(payload["project"]["version"])

    # -- keys ----------------------------------------------------------------

    def create_key(self, name=None):
        body = {} if name is None else {"name": name}
        payload, _ = self._request("POST", "/keys", body=body)
        key = payload["key"]
        return CloudKey(
            id=key["id"],
            name=key["name"],
            created_at=key.get("createdAt"),
            api_key=key["apiKey"],
        )

    def revoke_key(self, key_id):
        self._request("DELETE", f"/keys/{key_id}")
        return True
