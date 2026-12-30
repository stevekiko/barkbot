"""
Bark 推送模块 — 封装 Bark API 调用

Bark 通知级别：
  - active:        普通通知
  - timeSensitive: 时效性通知，可突破专注/勿扰模式
  - critical:      紧急通知，可绕过静音，最大音量响铃
"""

import asyncio
import logging

import httpx

logger = logging.getLogger(__name__)

# 三级通知参数配置
# 每个级别对应不同的 Bark API 参数
LEVELS = {
    # 级别 1：普通通知
    1: {
        "title": "消息提醒",
        "body": "你有一条新消息待查看",
        "level": "active",
    },
    # 级别 2：优先通知 — 突破专注模式
    2: {
        "title": "重要提醒",
        "body": "你有一条重要消息，请尽快查看",
        "level": "timeSensitive",
        "sound": "multiwayinvitation",
    },
    # 级别 3：紧急通知 — 绕过静音，最大音量，持续响铃
    3: {
        "title": "紧急通知",
        "body": "有紧急事项需要你立即处理！",
        "level": "critical",
        "volume": 10,       # 音量最大（0-10）
        "call": "1",         # 持续响铃（类似来电）
        "sound": "alarm",    # 闹钟铃声
    },
}

# 通知级别的中文标签（用于界面展示）
LEVEL_LABELS = {
    1: "📢 普通",
    2: "⚡ 优先",
    3: "🚨 紧急",
}


# 单次请求超时（秒）与重试间隔（秒）：首次失败后最多再试 2 次
REQUEST_TIMEOUT = 5
RETRY_DELAYS = (1, 2)

# 推送失败原因（用于界面展示）
ERR_KEY = "Bark Key 无效或已失效，请检查 Bark Key"
ERR_NETWORK = "连接 Bark 服务器失败（已自动重试），请稍后再试"
ERR_SERVER = "Bark 服务器暂时异常（已自动重试），请稍后再试"
ERR_REJECTED = "Bark 服务器拒绝了请求，请查看日志"
ERR_UNKNOWN = "推送时发生未知错误，请查看日志"


def _check_response(resp: httpx.Response) -> tuple[str | None, bool]:
    """解析 Bark 响应，返回 (失败原因, 是否值得重试)，成功时失败原因为 None"""
    if resp.status_code == 200:
        return None, False
    # Key 不存在，或设备已卸载 / 重装 Bark 导致令牌失效，重试没有意义
    detail = resp.text.lower().replace(" ", "")
    if any(k in detail for k in ("devicetoken", "unregistered")):
        return ERR_KEY, False
    if resp.status_code == 429 or resp.status_code >= 500:
        return ERR_SERVER, True
    return ERR_REJECTED, False


async def push(bark_server: str, bark_key: str, level: int) -> str | None:
    """
    向指定 Bark 设备发送推送通知，网络故障或服务器异常时自动重试

    参数:
        bark_server: Bark 服务器地址（如 https://api.day.app）
        bark_key:    设备的 Bark Key
        level:       通知级别（1=普通, 2=优先, 3=紧急）

    返回:
        None 推送成功；失败时返回可直接展示的原因
    """
    params = LEVELS.get(level, LEVELS[1])
    url = f"{bark_server.rstrip('/')}/{bark_key}"
    attempts = len(RETRY_DELAYS) + 1
    error = ERR_UNKNOWN
    try:
        async with httpx.AsyncClient(timeout=REQUEST_TIMEOUT) as client:
            for attempt in range(1, attempts + 1):
                try:
                    resp = await client.post(url, json=params)
                    error, retry = _check_response(resp)
                    if error is None:
                        return None
                    detail = f"HTTP {resp.status_code} {resp.text[:200]}"
                except httpx.TransportError as e:
                    error, retry = ERR_NETWORK, True
                    detail = repr(e)
                logger.warning(f"Bark 推送失败（第 {attempt}/{attempts} 次）: {detail}")
                if not retry or attempt == attempts:
                    break
                await asyncio.sleep(RETRY_DELAYS[attempt - 1])
    except Exception as e:
        logger.error(f"Bark 推送异常: {e!r}")
        return ERR_UNKNOWN
    return error
