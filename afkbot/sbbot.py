"""Starbound 假玩家 bot：连接、登录、停在目标世界里保持世界常驻。

目标世界由 ``SB_TARGET_WORLD`` 指定，支持：
  - ``CelestialWorld:x:y:z:planet[:satellite]``（星球世界，``=x.y`` 落点后缀会被忽略）
  - 裸坐标 ``x:y:z:planet``
  - ``ClientShipWorld:<uuid>``（某个玩家的船世界）
未设置时回退到旧变量 ``SB_TARGET_UUID``（视为 ``ClientShipWorld:<uuid>``）。
"""

from __future__ import annotations

import os
import select
import socket
import sys
import time

import sbproto as proto

HOST = os.environ.get("SB_HOST", "192.168.3.67")
PORT = int(os.environ.get("SB_PORT", "21025"))
NAME = os.environ.get("SB_NAME", "AFKBot")
SPECIES = os.environ.get("SB_SPECIES", "human")
ACCOUNT = os.environ.get("SB_ACCOUNT", "")
PASSWORD = os.environ.get("SB_PASSWORD", "")
TARGET_UUID = os.environ.get("SB_TARGET_UUID", "4919cae0796724cbc00913a588b06266")
TARGET_WORLD = os.environ.get("SB_TARGET_WORLD", "").strip()
TARGET_NAME = os.environ.get("SB_TARGET_NAME", "Romeo")
UUID_FILE = os.environ.get("SB_UUID_FILE", "")
WARP_MODE = os.environ.get("SB_WARP_MODE", "ship")
HB = os.environ.get("SB_HB", "step+ping")  # step+ping | ping | none | warp
SEND_ACK = os.environ.get("SB_ACK", "1") == "1"
DEBUG_ALL = os.environ.get("SB_DEBUG_ALL", "0") == "1"  # ship | player | chat | both
SPAWN_X = float(os.environ.get("SB_SPAWN_X", "500"))


def resolve_target_world() -> str:
    """返回最终的世界字符串（空表示不 warp）。"""
    if TARGET_WORLD:
        return TARGET_WORLD
    u = (TARGET_UUID or "").strip()
    if not u or u.lower() in ("none", "-"):
        return ""
    return "ClientShipWorld:" + u


LOG_PREFIX = "[sbbot]"

# 跨连接保留的 warp 冷却（秒）；避免目标离线时每次重连都发 warp
NEXT_WARP_AT = 0.0
WARP_RETRY_COOLDOWN = float(os.environ.get("SB_WARP_COOLDOWN", "600"))
FIRST_ATTEMPT_DONE = False
WARP_ON_START = os.environ.get("SB_WARP_ON_START", "1") == "1"


def log(*a):
    print(LOG_PREFIX, *a, flush=True)


def load_or_make_uuid() -> str:
    if UUID_FILE and os.path.exists(UUID_FILE):
        u = open(UUID_FILE).read().strip()
        if len(u) == 32:
            return u
    u = proto.random_uuid_hex()
    if UUID_FILE:
        try:
            open(UUID_FILE, "w").write(u)
        except OSError:
            pass
    return u


class Bot:
    QUIET_PACKETS = {
        proto.P[n] for n in (
            "Pause", "ServerInfo", "UniverseTimeUpdate", "CelestialResponse",
            "PlanetTypeUpdate", "ClientContextUpdate", "CentralStructureUpdate",
            "WorldLayoutUpdate", "WorldParametersUpdate", "UpdateTileProtection",
            "SetPlayerStart", "SetDungeonGravity", "SetDungeonBreathable",
            "FindUniqueEntityResponse", "Pong", "UpdateWorldProperties",
            "EntityCreate", "EntityUpdateSet", "EntityDestroy", "TileArrayUpdate",
            "TileUpdate", "TileLiquidUpdate", "TileDamageUpdate", "EnvironmentUpdate",
            "SystemWorldStart", "SystemWorldUpdate", "SystemObjectCreate",
            "SystemObjectDestroy", "SystemShipCreate", "SystemShipDestroy",
            "PlayerWarpResult", "GiveItem", "StepUpdate", "Ping", "Pong",
        ) if n in proto.P
    }

    def __init__(self) -> None:
        self.sock = socket.create_connection((HOST, PORT), timeout=15)
        self.sock.setblocking(False)
        self.buf = bytearray()
        self.my_uuid = load_or_make_uuid()
        self.connected = False
        self.in_world = False
        self.world_starts = 0
        self.last_step = 0.0
        self.t0 = time.monotonic()
        self.warp_sent_at = None
        self.warp_attempts = 0
        self.warp_ok = False
        self.warp_in_flight = False
        self.target_online = False
        self.server_uuid = None
        self.client_id = None
        self.last_ping = 0.0

    # ---------------- io
    def send(self, data: bytes) -> None:
        try:
            self.sock.sendall(data)
        except (BlockingIOError, InterruptedError):
            select.select([], [self.sock], [], 5)
            self.sock.sendall(data)

    def pump(self, timeout=0.05) -> list:
        r, _, _ = select.select([self.sock], [], [], timeout)
        if not r:
            return []
        try:
            chunk = self.sock.recv(65536)
        except BlockingIOError:
            return []
        if not chunk:
            raise ConnectionError("server closed connection")
        self.buf += chunk
        packets, consumed = proto.parse_frames(bytes(self.buf))
        if consumed:
            del self.buf[:consumed]
        return packets

    # ---------------- handshake
    def handshake(self) -> None:
        log(f"connecting to {HOST}:{PORT} as {NAME!r} uuid={self.my_uuid}")
        self.send(proto.packet_protocol_request())
        deadline = time.monotonic() + 15
        stage = "protocol"
        while time.monotonic() < deadline:
            for ptype, payload in self.pump(0.2):
                pname = proto.PACKET_BY_ID.get(ptype, f"?{ptype}")
                log("recv", pname, payload[:48].hex())
                if ptype == proto.P["ProtocolResponse"]:
                    rd = proto.Reader(payload or b"\x00")
                    allowed = rd.boolean()
                    log("protocol allowed =", allowed)
                    if not allowed:
                        raise RuntimeError("server rejected protocol version")
                    stage = "connect"
                    self.send(proto.packet_client_connect(
                        player_uuid=self.my_uuid,
                        player_name=NAME,
                        ship_species=SPECIES,
                        account=ACCOUNT,
                    ))
                elif ptype == proto.P["HandshakeChallenge"]:
                    rd = proto.Reader(payload)
                    salt = rd.bytes_()
                    h = proto.password_hash(PASSWORD, ACCOUNT, salt)
                    log("handshake challenge, sending response")
                    self.send(proto.packet_handshake_response(h))
                elif ptype == proto.P["ConnectFailure"]:
                    rd = proto.Reader(payload or b"\x00")
                    raise RuntimeError("ConnectFailure: " + rd.string())
                elif ptype == proto.P["ConnectSuccess"]:
                    rd = proto.Reader(payload or b"\x00")
                    self.client_id = rd.vlq_u()
                    self.server_uuid = payload[rd.i:rd.i + 16].hex()
                    log("ConnectSuccess clientId=", self.client_id)
                    self.connected = True
                    return
                elif ptype == proto.P["ServerDisconnect"]:
                    rd = proto.Reader(payload or b"\x00")
                    raise RuntimeError("ServerDisconnect: " + rd.string())
            if stage == "protocol" and time.monotonic() > deadline - 10:
                pass
        raise TimeoutError("handshake timeout")

    # ---------------- main loop
    def run(self) -> None:
        self.handshake()
        log("connected, entering main loop")
        while True:
            for ptype, payload in self.pump(0.2):
                self.on_packet(ptype, payload)
            now = time.monotonic()
            # 心跳：每秒一次 StepUpdate
            if "step" in HB and now - self.last_step >= 1.0:
                self.last_step = now
                self.send(proto.packet_step_update(now - self.t0))
            # ping 每 5 秒
            if "ping" in HB and now - self.last_ping >= 5.0:
                self.last_ping = now
                self.send(proto.packet_ping())
            if "ctx" in HB and now - getattr(self, "last_ctx", 0.0) >= 2.0:
                self.last_ctx = now
                self.send(proto.packet_client_context_noop())
            if "warp" in HB and now - getattr(self, "last_warp_hb", 0.0) >= 10.0:
                self.last_warp_hb = now
                self.send(proto.packet_player_warp_ownship())
            if now - getattr(self, "last_status", 0.0) >= 10.0:
                self.last_status = now
                log(f"status in_world={self.in_world} world_starts={self.world_starts} "
                    f"warp_attempts={self.warp_attempts} warp_at={self.warp_sent_at} "
                    f"elapsed={now - self.t0:.1f}s")
            self.maybe_warp(now)

    def on_packet(self, ptype: int, payload) -> None:
        pname = proto.PACKET_BY_ID.get(ptype, f"?{ptype}")
        if ptype == proto.P["WorldStart"]:
            self.world_starts += 1
            log("WorldStart #", self.world_starts, "-> ack")
            if SEND_ACK:
                self.send(proto.packet_world_start_ack())
                log("sent WorldStartAcknowledge")
            self.in_world = True
            self.warp_sent_at = None  # 允许在新世界里再次尝试
            if self.world_starts > 1:
                # 第二次 WorldStart = 已进入目标船世界
                self.warp_ok = True
                log(f"[OK] 已进入目标世界（第 {self.world_starts} 次 WorldStart），保持常驻")
            return
        if ptype == proto.P["WorldStop"]:
            log("WorldStop")
            self.in_world = False
            return
        if ptype in (proto.P["ServerDisconnect"], proto.P["ConnectFailure"]):
            reason = ""
            if payload:
                try:
                    reason = proto.Reader(payload).string()
                except Exception:  # noqa: BLE001
                    reason = payload[:60].hex()
            log(pname, ":", reason)
            raise ConnectionError(f"server closed: {reason}")
        if ptype == proto.P["PlayerWarpResult"]:
            raw = payload or b""
            ok = raw[:1] == b"\x01"
            log("PlayerWarpResult success =", ok, raw[:64].hex())
            if not ok and self.warp_sent_at is not None:
                # warp 请求被拒（如目标离线/无权限）——允许稍后重试
                self.warp_in_flight = False
            return
        if ptype == proto.P["ChatReceive"]:
            raw = payload or b""
            low = raw.lower()
            if TARGET_NAME.encode().lower() in low:
                if b"connected" in low:
                    log("chat: target player came online -> will warp")
                    self.target_online = True
                    self.warp_sent_at = None  # 立即尝试
                    global NEXT_WARP_AT
                    NEXT_WARP_AT = 0.0
                elif b"disconnected" in low:
                    log("chat: target player went offline")
                    self.target_online = False
            else:
                log("ChatReceive", raw[:120].hex())
            return
        if DEBUG_ALL:
            log(f"  <{pname}> {('compressed' if payload is None else str(len(payload))+'B')}")
        if ptype in self.QUIET_PACKETS:
            return
        log("packet", pname, "-", "compressed" if payload is None else f"{len(payload)}B")


    def maybe_warp(self, now: float) -> None:
        world = resolve_target_world()
        if not world:
            return
        if not self.in_world:
            return
        if self.warp_ok:
            return  # 已在目标世界，保持心跳即可
        # 第一次进世界后等 3 秒（等目标世界加载完成），再请求 warp
        ready_at = self.t0 + 3.0
        if now < ready_at:
            return
        if self.world_starts > 1:
            return  # 已经进入目标世界，停止重试
        if self.warp_sent_at is not None and now - self.warp_sent_at < 60.0:
            return
        global NEXT_WARP_AT, FIRST_ATTEMPT_DONE
        if now < NEXT_WARP_AT:
            return
        # 船世界要求船主在线（服务器才能创建/加载它）；星球世界不需要。
        if world.startswith("ClientShipWorld:") and not self.target_online:
            log(f"target ship owner offline, wait before warping to {world}")
        FIRST_ATTEMPT_DONE = True
        self.warp_attempts += 1
        self.warp_sent_at = now
        NEXT_WARP_AT = now + WARP_RETRY_COOLDOWN
        log(f"requesting warp to world {world} attempt {self.warp_attempts}")
        if WARP_MODE in ("ship", "world", "both"):
            try:
                pkt = proto.packet_player_warp_to_world(world, SPAWN_X)
            except ValueError as e:
                log(f"invalid target world {world!r}: {e}; giving up")
                self.warp_ok = True
                return
            self.send(pkt)
            log("sent PlayerWarp(WarpToWorld)")
        if WARP_MODE in ("chat", "both"):
            self.send(proto.packet_chat_send(f"/warp {TARGET_NAME}"))
            log("sent chat /warp", TARGET_NAME)


def main() -> int:
    backoff = 5
    while True:
        try:
            Bot().run()
        except SystemExit:
            raise
        except Exception as e:  # noqa: BLE001
            log(f"error: {type(e).__name__}: {e}; reconnecting in {backoff}s")
            time.sleep(backoff)
            backoff = min(backoff * 2, 60)


if __name__ == "__main__":
    sys.exit(main())
