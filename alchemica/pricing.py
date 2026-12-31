"""What model calls cost, in USD per million tokens (Claude API list prices, November 2026).

Cache writes are priced at 1.25x input (5-minute cache); cache reads at the listed rate, or
0.1x input where none is listed. Unknown models are priced like the most expensive one, so
budgets err on the safe side. Override or add models with [pricing] in alchemica.toml:

    [pricing."claude-opus-5-5"]
    input = 4.0
    output = 20.0
    cache_read = 0.2
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class Price:
    input: float
    output: float
    cache_read: float | None = None
    cache_write: float | None = None

    def cost(self, tokens: dict[str, int]) -> float:
        cache_read = self.cache_read if self.cache_read is not None else self.input * 0.1
        cache_write = self.cache_write if self.cache_write is not None else self.input * 1.25
        return (
            tokens.get("input", 0) * self.input
            + tokens.get("output", 0) * self.output
            + tokens.get("cache_read", 0) * cache_read
            + tokens.get("cache_write", 0) * cache_write
        ) / 1_000_000


PRICES: dict[str, Price] = {
    "claude-fable-5-2": Price(8, 40, 0.20),
    "claude-mythos-5-2": Price(8, 40, 0.20),
    "claude-fable-5-1": Price(10, 50),
    "claude-mythos-5-1": Price(10, 50),
    "claude-fable-5": Price(10, 50),
    "claude-opus-5-5": Price(4, 20, 0.20),
    "claude-opus-5": Price(5, 25),
    "claude-opus-4-8": Price(5, 25),
    "claude-opus-4-7": Price(5, 25),
    "claude-opus-4-6": Price(5, 25),
    "claude-sonnet-5-5": Price(2, 10, 0.10),
    "claude-sonnet-5": Price(2, 10),
    "claude-sonnet-4-6": Price(3, 15),
    "claude-haiku-5-5": Price(0.10, 0.50),
    "claude-haiku-4-5": Price(1, 5),
}
FALLBACK = Price(10, 50)  # unknown model: assume the most expensive


def price_for(model: str, overrides: dict[str, Price] | None = None) -> Price:
    table = {**PRICES, **(overrides or {})}
    if model in table:
        return table[model]
    for name in sorted(table, key=len, reverse=True):  # e.g. a dated or "-fast" variant
        if model.startswith(name):
            return table[name]
    return FALLBACK
