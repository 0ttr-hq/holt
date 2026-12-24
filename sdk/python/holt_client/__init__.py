"""Zero-dependency Python client for Holt."""

from .client import (
    AuthError,
    HoltClient,
    HoltError,
    NotFoundError,
    QuotaExceededError,
    RateLimitError,
)

__all__ = [
    "AuthError",
    "HoltClient",
    "HoltError",
    "NotFoundError",
    "QuotaExceededError",
    "RateLimitError",
]
__version__ = "0.1.0"
