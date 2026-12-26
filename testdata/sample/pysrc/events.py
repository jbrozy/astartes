"""Event bus with pluggable handlers."""
from abc import ABC, abstractmethod
from dataclasses import dataclass
import asyncio
import logging

log = logging.getLogger(__name__)


@dataclass
class Event:
    """A named event with payload."""
    name: str
    payload: dict


class Handler(ABC):
    @abstractmethod
    def handle(self, event: Event) -> None:
        """Process one event."""


class EventBus:
    """Dispatches events to subscribed handlers."""
    _instance = None

    def __new__(cls):
        if cls._instance is None:
            cls._instance = super().__new__(cls)
        return cls._instance

    def subscribe(self, name: str, handler: Handler) -> None:
        self._handlers.setdefault(name, []).append(handler)

    def publish(self, event: Event) -> int:
        count = 0
        for h in self._handlers.get(event.name, []):
            try:
                h.handle(event)
                count += 1
            except Exception as exc:
                log.warning("handler failed: %s", exc)
        return count

    async def publish_async(self, event: Event) -> None:
        await asyncio.sleep(0)
        self.publish(event)


def main():
    bus = EventBus()
    bus.publish(Event("start", {}))


if __name__ == "__main__":
    main()
