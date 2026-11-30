"""Starbound 协议底座：DataStream / VLQ / 包封帧 / 必要的包编码。"""

from __future__ import annotations

import hashlib
import struct

STAR_PROTOCOL_VERSION = 747
LEGACY_STREAM_VERSION = 0

# ---------------------------------------------------------------- PacketType
PACKET_NAMES = [
    "ProtocolRequest", "ProtocolResponse", "ServerDisconnect", "ConnectSuccess",
    "ConnectFailure", "HandshakeChallenge", "ChatReceive", "UniverseTimeUpdate",
    "CelestialResponse", "PlayerWarpResult", "PlanetTypeUpdate", "Pause",
    "ServerInfo", "ClientConnect", "ClientDisconnectRequest", "HandshakeResponse",
    "PlayerWarp", "FlyShip", "ChatSend", "CelestialRequest", "ClientContextUpdate",
    "WorldStart", "WorldStop", "WorldLayoutUpdate", "WorldParametersUpdate",
    "CentralStructureUpdate", "TileArrayUpdate", "TileUpdate", "TileLiquidUpdate",
    "TileDamageUpdate", "TileModificationFailure", "GiveItem", "EnvironmentUpdate",
    "UpdateTileProtection", "SetDungeonGravity", "SetDungeonBreathable",
    "SetPlayerStart", "FindUniqueEntityResponse", "Pong", "ModifyTileList",
    "DamageTileGroup", "CollectLiquid", "RequestDrop", "SpawnEntity", "ConnectWire",
    "DisconnectAllWires", "WorldClientStateUpdate", "FindUniqueEntity",
    "WorldStartAcknowledge", "Ping", "EntityCreate", "EntityUpdateSet",
    "EntityDestroy", "EntityInteract", "EntityInteractResult", "HitRequest",
    "DamageRequest", "DamageNotification", "EntityMessage", "EntityMessageResponse",
    "UpdateWorldProperties", "StepUpdate", "SystemWorldStart", "SystemWorldUpdate",
    "SystemObjectCreate", "SystemObjectDestroy", "SystemShipCreate",
    "SystemShipDestroy", "SystemObjectSpawn", "ReplaceTileList",
]
P = {name: i for i, name in enumerate(PACKET_NAMES)}
PACKET_BY_ID = {i: name for name, i in P.items()}

# ChatSendMode: 0 Broadcast, 1 Local, 2 Party, 3 Command
CHAT_MODE_COMMAND = 3
CHAT_MODE_BROADCAST = 0


# ---------------------------------------------------------------- VLQ
def vlq_u(n: int) -> bytes:
    n &= 0xFFFFFFFFFFFFFFFF
    groups = []
    if n == 0:
        groups = [0]
    else:
        while n:
            groups.append(n & 0x7F)
            n >>= 7
        groups.reverse()
    out = bytearray()
    for g in groups[:-1]:
        out.append(g | 0x80)
    out.append(groups[-1])
    return bytes(out)


def vlq_i(v: int) -> bytes:
    if v < 0:
        target = ((-(v + 1)) << 1) | 1
    else:
        target = v << 1
    return vlq_u(target)


# ---------------------------------------------------------------- writer
class Writer:
    def __init__(self) -> None:
        self.b = bytearray()

    # primitives (big endian)
    def u8(self, v: int):
        self.b.append(v & 0xFF)
        return self

    def u16(self, v: int):
        self.b += struct.pack(">H", v & 0xFFFF)
        return self

    def u32(self, v: int):
        self.b += struct.pack(">I", v & 0xFFFFFFFF)
        return self

    def u64(self, v: int):
        self.b += struct.pack(">Q", v & 0xFFFFFFFFFFFFFFFF)
        return self

    def i32(self, v: int):
        self.b += struct.pack(">i", v)
        return self

    def i64(self, v: int):
        self.b += struct.pack(">q", v)
        return self

    def f32(self, v: float):
        self.b += struct.pack(">f", v)
        return self

    def f64(self, v: float):
        self.b += struct.pack(">d", v)
        return self

    def boolean(self, v: bool):
        self.b.append(1 if v else 0)
        return self

    def raw(self, data: bytes):
        self.b += data
        return self

    # containers
    def string(self, s: str):
        data = s.encode("utf-8")
        self.b += vlq_u(len(data))
        self.b += data
        return self

    def bytes_(self, data: bytes):
        self.b += vlq_u(len(data))
        self.b += data
        return self

    def uuid(self, hexstr: str):
        raw = bytes.fromhex(hexstr.replace("-", ""))
        assert len(raw) == 16, "uuid must be 16 bytes"
        self.b += raw
        return self

    def vlq_u(self, n: int):
        self.b += vlq_u(n)
        return self

    def vlq_i(self, n: int):
        self.b += vlq_i(n)
        return self

    def string_set(self, items):
        self.b += vlq_u(len(items))
        for it in items:
            self.string(it)
        return self

    def data(self) -> bytes:
        return bytes(self.b)


# ---------------------------------------------------------------- reader
class Reader:
    def __init__(self, data: bytes) -> None:
        self.d = data
        self.i = 0

    def remaining(self) -> int:
        return len(self.d) - self.i

    def u8(self) -> int:
        v = self.d[self.i]
        self.i += 1
        return v

    def boolean(self) -> bool:
        return self.u8() != 0

    def vlq_u(self) -> int:
        x = 0
        while True:
            if self.i >= len(self.d):
                raise EOFError("vlq truncated")
            oct_ = self.u8()
            x = (x << 7) | (oct_ & 0x7F)
            if not (oct_ & 0x80):
                return x

    def vlq_i(self) -> int:
        src = self.vlq_u()
        if src & 1:
            return -((src >> 1)) - 1
        return src >> 1

    def string(self) -> str:
        n = self.vlq_u()
        s = self.d[self.i:self.i + n].decode("utf-8", "replace")
        self.i += n
        return s

    def bytes_(self) -> bytes:
        n = self.vlq_u()
        s = self.d[self.i:self.i + n]
        self.i += n
        return s


# ---------------------------------------------------------------- framing
def frame(packet_type: int, payload: bytes) -> bytes:
    """TcpPacketSocket 封帧：1 字节类型 + 有符号 VLQ 长度 + 负载（正数=未压缩）。"""
    if not payload:
        # 协议要求包体非空
        payload = b"\x00"
    return bytes([packet_type]) + vlq_i(len(payload)) + payload


def parse_frames(buf: bytes):
    """返回 (packets, consumed)。packets = [(type, payload_or_None)]

    payload 为 None 表示服务端把这一批包压缩了（zstd）；我们只需要包类型，
    因此直接跳过负载不解压，避免依赖 zstd。
    """
    out = []
    i = 0
    while i < len(buf):
        if i + 1 > len(buf):
            break
        ptype = buf[i]
        i += 1
        # 有符号 VLQ
        x = 0
        start = i
        ok = False
        while i < len(buf):
            oct_ = buf[i]
            i += 1
            x = (x << 7) | (oct_ & 0x7F)
            if not (oct_ & 0x80):
                ok = True
                break
        if not ok:
            return out, start - 1
        signed = -((x >> 1)) - 1 if (x & 1) else (x >> 1)
        compressed = signed < 0
        length = -signed if compressed else signed
        if i + length > len(buf):
            return out, start - 1
        payload = None if compressed else buf[i:i + length]
        out.append((ptype, payload))
        i += length
    return out, i


# ---------------------------------------------------------------- packets
def packet_protocol_request(version: int = STAR_PROTOCOL_VERSION) -> bytes:
    return frame(P["ProtocolRequest"], Writer().u32(version).data())


def packet_client_connect(
    *,
    player_uuid: str,
    player_name: str,
    ship_species: str = "human",
    account: str = "",
    allow_assets_mismatch: bool = True,
    intro_complete: bool = True,
) -> bytes:
    w = Writer()
    w.bytes_(b"")                      # assetsDigest
    w.boolean(allow_assets_mismatch)
    w.uuid(player_uuid)
    w.string(player_name)
    w.string(ship_species)
    w.vlq_u(0)                         # shipChunks: 空 HashMap
    # ShipUpgrades
    w.u32(0)                           # shipLevel
    w.u32(0)                           # maxFuel
    w.u32(0)                           # crewSize
    w.f32(0.0)                         # fuelEfficiency
    w.f32(0.0)                         # shipSpeed
    w.string_set([])                   # capabilities
    w.boolean(intro_complete)
    w.string(account)
    # legacy -> 不写 info
    return frame(P["ClientConnect"], w.data())


def packet_handshake_response(pass_hash: bytes) -> bytes:
    w = Writer()
    w.bytes_(pass_hash)
    return frame(P["HandshakeResponse"], w.data())


def packet_world_start_ack() -> bytes:
    return frame(P["WorldStartAcknowledge"], Writer().boolean(False).data())


def packet_step_update(remote_time: float) -> bytes:
    # legacy: vlqU(round(remoteTime * 60))
    return frame(P["StepUpdate"], vlq_u(int(round(remote_time * 60.0))))


def packet_ping() -> bytes:
    # legacy: 一个 bool false 占位
    return frame(P["Ping"], Writer().boolean(False).data())


def packet_chat_send(text: str, mode: int = CHAT_MODE_COMMAND) -> bytes:
    w = Writer()
    w.string(text)
    w.u8(mode)
    # streamCompatVersion=0 (<5) -> 不写 data
    return frame(P["ChatSend"], w.data())


# ---------------------------------------------------------------------------
# MVariant 标签偏移（关键！）
#
# C++ 里 MVariant<T...> 实际是 Variant<MVariantEmpty, T...>，
# 所以 tag 0 = “空”，真正的类型从 tag 1 开始！早期把 tag 当成从 0 起，
# 导致服务端把 WarpToWorld 当成空 variant，warp 永远不生效。
#
#   WarpAction   : 0=empty, 1=WarpToWorld, 2=WarpToPlayer, 3=WarpAlias
#   WorldId      : 0=empty, 1=Celestial,  2=ClientShipWorldId, 3=Instance,
#                  4=Custom, 5=ClientCustomWorldId
#   SpawnTarget  : 0=empty, 1=UniqueEntity(String), 2=Position(Vec2F), 3=X(float)
#
# 已在实验服实测：action=1 + world=2 + spawn=3 + deploy 能真正把玩家传送到目标船。
# ---------------------------------------------------------------------------

def packet_player_warp_to_player(target_uuid: str, deploy: bool = False) -> bytes:
    """WarpToPlayer(uuid)。action tag 2。"""
    w = Writer()
    w.u8(2)                 # WarpAction -> WarpToPlayer
    w.uuid(target_uuid)
    w.boolean(deploy)
    return frame(P["PlayerWarp"], w.data())


def packet_player_warp_ownship() -> bytes:
    """WarpAlias::OwnShip。WarpAlias = enum { Return=0, OrbitedWorld=1, OwnShip=2 }。

    WarpAction tag 3 = WarpAlias；枚举底层是有符号 int，按 4 字节写。
    """
    w = Writer()
    w.u8(3)                 # WarpAction -> WarpAlias
    w.u32(2)                # WarpAlias::OwnShip
    w.boolean(False)        # deploy
    return frame(P["PlayerWarp"], w.data())


def packet_player_warp_to_ship(ship_uuid: str, x: float = 500.0) -> bytes:
    """WarpToWorld{ world = ClientShipWorldId(uuid), target = SpawnTargetX(x) }。

    WarpAction   tag 1 = WarpToWorld
    WorldId      tag 2 = ClientShipWorldId
    SpawnTarget  tag 3 = SpawnTargetX
    实测可真正把玩家传送到目标船世界（需要 secureWarps 关闭或调用者是管理员/同队）。
    """
    w = Writer()
    w.u8(1)                 # WarpAction -> WarpToWorld
    w.u8(2)                 # WorldId -> ClientShipWorldId
    w.uuid(ship_uuid)
    w.u8(3)                 # SpawnTarget -> SpawnTargetX
    w.f32(x)
    w.boolean(False)        # deploy
    return frame(P["PlayerWarp"], w.data())


def packet_player_warp_to_celestial(
    x: int, y: int, z: int, planet: int, satellite: int = 0, x_pos: float = 500.0
) -> bytes:
    """WarpToWorld{ world = CelestialWorldId(CelestialCoordinate), target = SpawnTargetX }。

    CelestialCoordinate 序列化 = Vec3I location(3×int32) + int planet + int satellite，
    即 5 个 big-endian int32（共 20 字节）。
    坐标写法对应日志/游戏里的 ``x:y:z:planet[:satellite]``。
    """
    w = Writer()
    w.u8(1)                 # WarpAction -> WarpToWorld
    w.u8(1)                 # WorldId    -> CelestialWorldId
    w.i32(x).i32(y).i32(z).i32(planet).i32(satellite)
    w.u8(3)                 # SpawnTarget -> SpawnTargetX
    w.f32(x_pos)
    w.boolean(False)        # deploy
    return frame(P["PlayerWarp"], w.data())


def parse_world_spec(spec: str):
    """把 ``CelestialWorld:x:y:z[:planet[:satellite]]`` / ``ClientShipWorld:<uuid>``
    解析成 (kind, args) 供 packet_player_warp_to_world 使用。

    也接受日志里的 ``=x.y`` 落点后缀和裸 ``x:y:z:planet`` 坐标。
    """
    s = (spec or "").strip()
    if not s:
        raise ValueError("empty world spec")
    # 去掉 warp 落点后缀，例如 "ClientShipWorld:xxx=500" / "...=995.25.957"
    if "=" in s:
        s = s.split("=", 1)[0]
    if s.startswith("CelestialWorld:"):
        body = s[len("CelestialWorld:"):]
    elif s.startswith("ClientShipWorld:"):
        return "ship", s[len("ClientShipWorld:"):].strip().lower()
    else:
        body = s
    nums = [p for p in body.split(":") if p != ""]
    if len(nums) < 4:
        raise ValueError(f"not a celestial coordinate: {spec!r}")
    try:
        vals = [int(n) for n in nums[:5]]
    except ValueError:
        raise ValueError(f"not a celestial coordinate: {spec!r}") from None
    while len(vals) < 5:
        vals.append(0)
    return "celestial", tuple(vals)


def packet_player_warp_to_world(spec: str, x_pos: float = 500.0) -> bytes:
    """按世界字符串生成 PlayerWarp：支持星球坐标和船世界 uuid。"""
    kind, args = parse_world_spec(spec)
    if kind == "ship":
        if len(args) != 32:
            raise ValueError(f"bad ship uuid: {args!r}")
        return packet_player_warp_to_ship(args, x_pos)
    x, y, z, planet, satellite = args
    return packet_player_warp_to_celestial(x, y, z, planet, satellite, x_pos)


def packet_client_context_update(payload: bytes = b"\x00") -> bytes:
    w = Writer()
    w.bytes_(payload)
    return frame(P["ClientContextUpdate"], w.data())


def packet_client_context_noop() -> bytes:
    """一个「什么都不变」的 ClientContextUpdate。

    ClientContext::readUpdate 的格式（legacy，rules.version()==0，所以跳过 customWorldUpdates）：
        ByteArray           rpc 数据
        ByteArray           shipUpdates
        [version>=15] StringMap<ByteArray> customWorldUpdates   <- legacy 下不读
        ByteArray           netGroup 的 NetElement 增量

    三个都传空 ByteArray，客户端上下文就不会有任何改动。
    """
    w = Writer()
    w.bytes_(b"")   # rpc
    w.bytes_(b"")   # shipUpdates
    w.bytes_(b"")   # netGroup delta
    return frame(P["ClientContextUpdate"], w.data())


# ---------------------------------------------------------------- helpers
def password_hash(password: str, account: str, salt: bytes) -> bytes:
    """服务端：sha256(password + account + salt)"""
    return hashlib.sha256((password + account).encode("utf-8") + salt).digest()


def random_uuid_hex() -> str:
    import os
    return os.urandom(16).hex()
