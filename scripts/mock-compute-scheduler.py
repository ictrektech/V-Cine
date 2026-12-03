#!/usr/bin/env python3
"""模拟 V-Scheduler 控制器，用于 v-cine「节点管理」的手工联调。

只实现 v-cine 用到的子集：

    GET    /scheduler/api/v1/managed-nodes
    GET    /scheduler/api/v1/backend-deployment-access/<app>
    GET    /scheduler/api/v1/backend-deployments
    POST   /scheduler/api/v1/backend-deployments
    GET    /scheduler/api/v1/backend-deployments/<id>
    DELETE /scheduler/api/v1/backend-deployments/<id>
    GET    /scheduler/api/v1/backend-deployments/<id>/models
    POST   /scheduler/api/v1/backend-deployments/<id>/start
    POST   /scheduler/api/v1/backend-deployments/<id>/stop

AUTOMATIC=True 模拟「已声明发布镜像」的自动访问（部署会上报通道模式）；
改成 False 可模拟手工授权：只接受 backend-deployment-access 里的仓库与节点。

用法：
    python3 scripts/mock-compute-scheduler.py            # 监听 0.0.0.0:18090
    python3 scripts/mock-compute-scheduler.py 18091      # 指定端口

在 v-cine 管理页把「调度器地址」填成容器可达的地址：
    Docker 内访问宿主：http://172.17.0.1:18090/scheduler/api/v1

本脚本只用于联调，不会真实部署容器。
"""

import json
import sys
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

API_PREFIX = "/scheduler/api/v1"
AUTOMATIC = True
REPOSITORY = "localhost/v-cine-worker"
NODES = [
    {
        "id": "mock-node-a",
        "name": "书房",
        "address": "10.0.0.5",
        "profile": "jetson-orin",
        "detected_profile": "jetson-orin",
        "compatible_profiles": ["jetson-orin", "arm-cpu"],
        "gpu_model": "Orin",
        "arch": "aarch64",
        "status": "online",
    },
    {
        "id": "mock-node-b",
        "name": "客厅",
        "address": "10.0.0.6",
        "profile": "jetson-thor",
        "detected_profile": "jetson-thor",
        "compatible_profiles": ["jetson-thor", "dgx-spark"],
        "gpu_model": "Thor",
        "arch": "aarch64",
        "status": "online",
    },
]
DEPLOYMENTS = []


def envelope(data, code="OK"):
    return {"code": code, "category": "v-scheduler", "data": data, "msg": code, "version": "1"}


def image_allowed(image):
    """复刻 V-Scheduler 的镜像规则：仓库/路径:标签，仓库段含点、冒号或为 localhost。"""
    name = image.split("@", 1)[0]
    if "/" not in name or ":" not in name:
        return False
    repository, _, _tag = name.rpartition(":")
    registry = repository.split("/", 1)[0]
    if registry != "localhost" and "." not in registry and ":" not in registry:
        return False
    return repository == REPOSITORY


def access():
    if AUTOMATIC:
        return {
            "automatic": True,
            "images": {node["profile"]: REPOSITORY + ":dev" for node in NODES},
            "repositories": [REPOSITORY],
            "targets": [],
        }
    return {
        "automatic": False,
        "images": {},
        "repositories": [REPOSITORY],
        "targets": [
            {"id": node["id"], "kind": "ssh", "profile": node["profile"]} for node in NODES
        ],
    }


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stderr.write("[mock-scheduler] " + (fmt % args) + "\n")

    def send_json(self, status, payload):
        body = json.dumps(payload, ensure_ascii=False).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def read_json(self):
        length = int(self.headers.get("Content-Length") or 0)
        if length <= 0:
            return {}
        try:
            return json.loads(self.rfile.read(length) or b"{}")
        except json.JSONDecodeError:
            return {}

    def deployment(self, dep_id):
        return next((dep for dep in DEPLOYMENTS if dep["id"] == dep_id), None)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == API_PREFIX + "/managed-nodes":
            self.send_json(200, envelope({"items": NODES, "can_manage": False}))
            return
        if path.startswith(API_PREFIX + "/backend-deployment-access/"):
            self.send_json(200, envelope(access()))
            return
        if path == API_PREFIX + "/backend-deployments":
            self.send_json(200, envelope({"items": DEPLOYMENTS}))
            return
        if path.startswith(API_PREFIX + "/backend-deployments/") and path.endswith("/models"):
            self.send_json(200, envelope({"items": []}))
            return
        if path.startswith(API_PREFIX + "/backend-deployments/"):
            dep = self.deployment(path[len(API_PREFIX + "/backend-deployments/"):])
            if dep is None:
                self.send_json(404, envelope({}, "BACKEND_DEPLOYMENT_NOT_FOUND"))
                return
            self.send_json(200, envelope(dep))
            return
        self.send_json(404, envelope({}, "NOT_FOUND"))

    def do_DELETE(self):
        path = self.path.split("?", 1)[0]
        if path.startswith(API_PREFIX + "/backend-deployments/"):
            dep = self.deployment(path[len(API_PREFIX + "/backend-deployments/"):])
            if dep is None:
                self.send_json(404, envelope({}, "BACKEND_DEPLOYMENT_NOT_FOUND"))
                return
            dep["state"] = "removed"
            dep["endpoint"] = ""
            sys.stderr.write("[mock-scheduler] remove %s\n" % dep["id"])
            self.send_json(200, envelope(dep))
            return
        self.send_json(404, envelope({}, "NOT_FOUND"))

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        if path == API_PREFIX + "/backend-deployments":
            body = self.read_json()
            target = body.get("target") or {}
            image = str(body.get("image") or "")
            if not image_allowed(image):
                sys.stderr.write(
                    "[mock-scheduler] reject image=%r (need registry/path:tag such as %s:dev)\n"
                    % (image, REPOSITORY)
                )
                self.send_json(422, envelope({}, "INVALID_REQUEST"))
                return
            mode = str((body.get("config") or {}).get("mode") or "")
            if mode == "application-backend-v1" and not AUTOMATIC:
                self.send_json(409, envelope({}, "BACKEND_IMAGE_NOT_PUBLISHED"))
                return
            dep = {
                "id": "mock-" + uuid.uuid4().hex[:8],
                "app_id": "com.ictrek.v-cine",
                "target_id": target.get("id", ""),
                "target_kind": target.get("kind", "ssh"),
                "profile": target.get("profile", ""),
                "image": image,
                "state": "running",
                "endpoint": "http://%s:42080" % target.get("id", ""),
                "last_error": "",
            }
            DEPLOYMENTS.append(dep)
            sys.stderr.write("[mock-scheduler] deploy %s on %s\n" % (image, dep["target_id"]))
            self.send_json(200, envelope(dep))
            return
        for action, state in (("start", "running"), ("stop", "stopped")):
            suffix = "/" + action
            if path.startswith(API_PREFIX + "/backend-deployments/") and path.endswith(suffix):
                dep = self.deployment(path[len(API_PREFIX + "/backend-deployments/"):-len(suffix)])
                if dep is None:
                    self.send_json(404, envelope({}, "BACKEND_DEPLOYMENT_NOT_FOUND"))
                    return
                if dep["state"] == "removed":
                    self.send_json(409, envelope({}, "BACKEND_STATE_CONFLICT"))
                    return
                dep["state"] = state
                sys.stderr.write("[mock-scheduler] %s %s\n" % (action, dep["id"]))
                self.send_json(200, envelope(dep))
                return
        self.send_json(404, envelope({}, "NOT_FOUND"))


def main():
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18090
    server = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    sys.stderr.write(
        "[mock-scheduler] listening on %d (automatic=%s, repository=%s)\n"
        % (port, AUTOMATIC, REPOSITORY)
    )
    server.serve_forever()


if __name__ == "__main__":
    main()
