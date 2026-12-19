import asyncio
import base64
import json
import os
from pathlib import Path
import tempfile
import uuid

from pymobiledevice3.lockdown import create_using_usbmux
from pymobiledevice3.remote.tunnel_service import (
    PairingDataComponentType as Tag,
    RemotePairingLockdownService,
)


class Enrollment(RemotePairingLockdownService):
    @property
    def pair_record(self):
        return None

    async def enroll(self):
        self.identifier = str(uuid.uuid4()).upper()
        await self._attempt_pair_verify()
        if await self._validate_pairing():
            raise RuntimeError("Unexpected pre-existing identity")
        self._init_srp_context(await self._request_pair_consent())
        await self._verify_proof()
        peer = self.decode_tlv(await self._save_pair_record_on_peer())
        key = peer[Tag.PUBLIC_KEY]
        if len(key) != 32 or not self.peer_alt_irk:
            raise RuntimeError("Incomplete USB identity")
        return {
            "host": self.identifier,
            "seed": self.ed25519_private_key.private_bytes_raw(),
            "peer": key,
            "identity": peer[Tag.IDENTIFIER],
            "irk": self.peer_alt_irk,
        }


async def main():
    if not __debug__:
        raise RuntimeError("Enrollment needs Python validation enabled")
    os.umask(0o077)
    config_root = Path(os.environ.get("XDG_CONFIG_HOME", Path.home() / ".config"))
    folder = config_root / "uclip" / "iphone"
    device_file = folder / "device"
    if not device_file.exists():
        legacy = config_root / "phoneclip" / "device"
        if legacy.exists():
            folder.mkdir(parents=True, exist_ok=True)
            device_file.write_text(legacy.read_text().strip())
    device = device_file.read_text().strip()
    async with await create_using_usbmux(
        serial=device, connection_type="USB", autopair=False, usbmux_address="/var/run/usbmuxd"
    ) as phone:
        if not phone.paired or phone.udid != device:
            raise RuntimeError("Connect the USB-paired iPhone first")
        service = await Enrollment.create(phone)
        try:
            data = await service.enroll()
        finally:
            await service.close()
    data["device"] = device
    folder.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(mode="w", dir=folder, delete=False) as f:
        json.dump(data, f, default=lambda b: base64.b64encode(b).decode())
    os.replace(f.name, folder / "wireless.json")
    print("Enrolled the USB-paired iPhone for RemotePairing.")


if __name__ == "__main__":
    asyncio.run(asyncio.wait_for(main(), 60))
