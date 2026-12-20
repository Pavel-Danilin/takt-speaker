import asyncio
import json
import sys
import unittest
from pathlib import Path
from unittest.mock import AsyncMock, MagicMock

from aiohttp import WSMsgType, web
from aiohttp.test_utils import AioHTTPTestCase

sys.path.insert(0, str(Path(__file__).resolve().parent))

from config import Settings

import server


def _test_settings() -> Settings:
    return Settings(
        host="127.0.0.1",
        port=0,
        gemini_api_key="test-dummy-key",
        gemini_model="gemini-4-live",
        gemini_voice="Leda",
        yandex_music_token="",
        takt_webhook_secret="",
        vosk_model_dir=Path("/nonexistent-vosk-model-dir"),
        wake_words=["окей гугл"],
        session_log_dir=None,
        audio_capture_dir=None,
        timers_file=None,
        takt_bridge_env=None,
        ws_keepalive_sec=60.0,
    )


class _StubWakeWord:
    def __init__(self) -> None:
        self.phrases = ["окей гугл"]
        self.feed_calls = 0
        self.feed_text_calls = 0
        self.reset_calls = 0

    def feed(self, _pcm: bytes, *, music_playing: bool = False) -> str | None:
        self.feed_calls += 1
        return None

    def feed_text(self, _pcm: bytes) -> tuple[str, bool]:
        self.feed_text_calls += 1
        return "", False

    def reset(self, cooldown_sec: float | None = None) -> None:
        self.reset_calls += 1


class TestHardwareMicMute(AioHTTPTestCase):
    async def get_application(self) -> web.Application:
        bridge = server.SpeakerBridge(_test_settings())
        bridge.wakeword = _StubWakeWord()
        bridge.gemini.start = MagicMock()
        bridge.gemini.stop = AsyncMock()
        bridge.gemini.push_mic_audio = MagicMock()
        bridge.gemini.set_last_erle = MagicMock()
        bridge.gemini.interrupt_speaking = AsyncMock()
        app = web.Application()
        app[server.BRIDGE_KEY] = bridge
        app.router.add_get("/ws", bridge.handle_ws)
        return app

    @property
    def bridge(self) -> server.SpeakerBridge:
        return self.app[server.BRIDGE_KEY]

    async def test_ws_drops_mic_frames_when_hw_muted_and_resumes_on_unmute(self) -> None:
        bridge = self.bridge
        aec_mock = MagicMock(return_value=(b"\x01\x00" * 640, b"\x02\x00" * 640, 100.0, 80.0))
        write_ref_mock = MagicMock()
        bridge.aec.process_3ch_40ms = aec_mock
        bridge.session_log.write_ref_pcm = write_ref_mock

        pcm_1ch = b"\x01\x00" * 640
        pcm_3ch = b"\x01\x00" * (640 * 3)

        async with self.client.ws_connect("/ws") as ws:
            await ws.send_json({"type": "hello", "device": "xiaomi-as09a", "muted": True})
            msg = await asyncio.wait_for(ws.receive_json(), timeout=1.0)
            self.assertEqual(msg, {"type": "led", "state": "muted"})
            self.assertTrue(bridge._hw_muted)

            # Frames sent while muted must be dropped before AEC, ref logging, wakeword, prebuf, and Gemini,
            # even if a dialog is active (e.g. frames in flight or announce-only dialog).
            bridge._active = True
            await ws.send_bytes(bytes([server.FRAME_MIC_REF]) + pcm_3ch)
            await ws.send_bytes(bytes([server.FRAME_MIC]) + pcm_1ch)
            # Round-trip a control message while _active=True so preceding frames are processed in active state.
            await ws.send_json({"type": "button", "button": {"name": "action", "state": "down", "code": 111}})
            msg = await asyncio.wait_for(ws.receive_json(), timeout=1.0)
            self.assertEqual(msg, {"type": "led", "state": "muted"})

            bridge._active = False
            await ws.send_bytes(bytes([server.FRAME_MIC_REF]) + pcm_3ch)
            await ws.send_bytes(bytes([server.FRAME_MIC]) + pcm_1ch)
            await ws.send_json({"type": "button", "button": {"name": "action", "state": "down", "code": 111}})
            msg = await asyncio.wait_for(ws.receive_json(), timeout=1.0)
            self.assertEqual(msg, {"type": "led", "state": "muted"})

            aec_mock.assert_not_called()
            write_ref_mock.assert_not_called()
            bridge.gemini.push_mic_audio.assert_not_called()
            self.assertEqual(bridge.wakeword.feed_calls, 0)
            self.assertEqual(bridge.wakeword.feed_text_calls, 0)
            self.assertEqual(bridge._local_prebuf, [])
            self.assertFalse(bridge.is_active)

            # Flip mic_switch back ON: unmute, LED -> idle, play wake chime, resume audio pipeline.
            await ws.send_json({"type": "button", "button": {"name": "mic_switch", "state": "on", "code": 4}})
            led_msg = await asyncio.wait_for(ws.receive_json(), timeout=1.0)
            chime_msg = await asyncio.wait_for(ws.receive(), timeout=1.0)
            self.assertEqual(led_msg, {"type": "led", "state": "idle"})
            self.assertEqual(chime_msg.type, WSMsgType.BINARY)
            self.assertEqual(chime_msg.data[0], server.FRAME_VOICE)
            self.assertFalse(bridge._hw_muted)

            # Now audio frames flow through AEC, ref logging, and wakeword again.
            await ws.send_bytes(bytes([server.FRAME_MIC_REF]) + pcm_3ch)
            await ws.send_bytes(bytes([server.FRAME_MIC]) + pcm_1ch)
            # Sync via another control frame.
            await ws.send_json({"type": "hello", "device": "xiaomi-as09a", "muted": False})
            led_after = await asyncio.wait_for(ws.receive_json(), timeout=1.0)
            self.assertEqual(led_after, {"type": "led", "state": "idle"})

            self.assertEqual(aec_mock.call_count, 1)
            self.assertEqual(write_ref_mock.call_count, 1)
            self.assertEqual(bridge.wakeword.feed_calls, 2)

    async def test_mic_switch_off_closes_active_dialog_and_local_listening(self) -> None:
        bridge = self.bridge
        sent_ctrl: list[dict] = []
        sent_voice: list[bytes] = []

        async def fake_send_json(payload: dict) -> None:
            sent_ctrl.append(payload)

        async def fake_send_voice(pcm: bytes) -> None:
            sent_voice.append(pcm)

        bridge.send_json = fake_send_json
        bridge.send_voice_pcm = fake_send_voice

        # 1) Active dialog interrupted by mic_switch: off
        await bridge.activate_dialog(reason="test", play_chime=False)
        self.assertTrue(bridge.is_active)
        sent_ctrl.clear()

        await bridge._handle_ctrl(
            json.dumps({"type": "button", "button": {"name": "mic_switch", "state": "off", "code": 4}})
        )
        self.assertTrue(bridge._hw_muted)
        self.assertFalse(bridge.is_active)
        bridge.gemini.stop.assert_awaited_once()
        self.assertEqual(sent_voice, [])  # silent=True: no sleep chime
        led_states = [m["state"] for m in sent_ctrl if m.get("type") == "led"]
        self.assertTrue(led_states)
        self.assertTrue(all(st == "muted" for st in led_states))

        # 2) Local listening window interrupted by mic_switch: off
        bridge._hw_muted = False
        await bridge._start_local_listen("окей гугл")
        bridge._local_prebuf.append(b"\x01\x00" * 640)
        self.assertTrue(bridge._local_listening)
        sent_ctrl.clear()

        await bridge._handle_ctrl(
            json.dumps({"type": "button", "button": {"name": "mic_switch", "state": "off", "code": 4}})
        )
        self.assertTrue(bridge._hw_muted)
        self.assertFalse(bridge._local_listening)
        self.assertEqual(bridge._local_prebuf, [])
        self.assertEqual(sent_ctrl[-1], {"type": "led", "state": "muted"})

        # 3) Race guards: _start_local_listen and _escalate_local_to_gemini exit immediately while muted
        bridge.gemini.start.reset_mock()
        await bridge._start_local_listen("окей гугл")
        self.assertFalse(bridge._local_listening)
        bridge._local_listening = True
        bridge._local_prebuf.append(b"\x03\x00" * 640)
        await bridge._escalate_local_to_gemini()
        self.assertFalse(bridge.is_active)
        bridge.gemini.start.assert_not_called()

    async def test_hello_muted_deactivates_active_dialog_and_sets_muted_led(self) -> None:
        bridge = self.bridge
        sent_ctrl: list[dict] = []

        async def fake_send_json(payload: dict) -> None:
            sent_ctrl.append(payload)

        bridge.send_json = fake_send_json

        await bridge.activate_dialog(reason="test", play_chime=False)
        bridge._local_listening = True
        bridge._local_prebuf.append(b"\x01\x00" * 640)
        sent_ctrl.clear()

        await bridge._handle_ctrl(json.dumps({"type": "hello", "device": "xiaomi-as09a", "muted": True}))
        self.assertTrue(bridge._hw_muted)
        self.assertFalse(bridge.is_active)
        self.assertFalse(bridge._local_listening)
        self.assertEqual(bridge._local_prebuf, [])
        bridge.gemini.stop.assert_awaited_once()
        led_states = [m["state"] for m in sent_ctrl if m.get("type") == "led"]
        self.assertTrue(led_states)
        self.assertTrue(all(st == "muted" for st in led_states))

    async def test_send_led_clamps_non_alert_states_when_hw_muted(self) -> None:
        bridge = self.bridge
        sent_ctrl: list[dict] = []

        async def fake_send_json(payload: dict) -> None:
            sent_ctrl.append(payload)

        bridge.send_json = fake_send_json
        bridge._hw_muted = True

        for state in ("listening", "idle", "thinking", "speaking", "muted"):
            await bridge.send_led(state)
        for alert in ("takt_lead", "error"):
            await bridge.send_led(alert)

        led_states = [m["state"] for m in sent_ctrl if m.get("type") == "led"]
        self.assertEqual(led_states, ["muted", "muted", "muted", "muted", "muted", "takt_lead", "error"])

    async def test_action_button_ignored_when_hw_muted(self) -> None:
        bridge = self.bridge
        sent_ctrl: list[dict] = []

        async def fake_send_json(payload: dict) -> None:
            sent_ctrl.append(payload)

        bridge.send_json = fake_send_json
        bridge._hw_muted = True

        await bridge._handle_ctrl(
            json.dumps({"type": "button", "button": {"name": "action", "state": "down", "code": 111}})
        )
        self.assertFalse(bridge.is_active)
        bridge.gemini.start.assert_not_called()
        self.assertEqual(sent_ctrl, [{"type": "led", "state": "muted"}])

        # Unknown mic_switch state must not silently unmute.
        await bridge._handle_ctrl(
            json.dumps({"type": "button", "button": {"name": "mic_switch", "state": "", "code": 4}})
        )
        self.assertTrue(bridge._hw_muted)


if __name__ == "__main__":
    unittest.main()
