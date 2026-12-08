import asyncio
import json
import unittest
from typing import List

import httpx

from ogem import (
    APIError,
    AsyncClient,
    AuthenticationError,
    Client,
    Models,
    ProviderError,
    RateLimitError,
    TenantError,
    ValidationError,
)
from ogem.client import _join_url


class TestURLJoining(unittest.TestCase):
    def test_preserves_base_path_prefix(self):
        self.assertEqual(
            _join_url("https://gw.example.com/ogem/v1", "/chat/completions"),
            "https://gw.example.com/ogem/v1/chat/completions",
        )
        self.assertEqual(
            _join_url("https://gw.example.com/ogem/v1/", "chat/completions"),
            "https://gw.example.com/ogem/v1/chat/completions",
        )
        self.assertEqual(
            _join_url("http://localhost:8080/", "/v1/chat/completions"),
            "http://localhost:8080/v1/chat/completions",
        )


class TestClientAndExceptions(unittest.TestCase):
    def _make_client(self, handler, base_url="https://gw.example.com/ogem"):
        transport = httpx.MockTransport(handler)
        return Client(base_url=base_url, api_key="test-key", transport=transport)

    def test_request_url_preserves_prefix(self):
        seen_urls: List[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen_urls.append(str(request.url))
            return httpx.Response(
                200,
                json={
                    "id": "chatcmpl-1",
                    "object": "chat.completion",
                    "created": 1796720000,
                    "model": Models.GPT_6_2_ASTRA,
                    "choices": [
                        {
                            "index": 0,
                            "message": {"role": "assistant", "content": "Hello!"},
                            "finish_reason": "stop",
                        }
                    ],
                    "usage": {
                        "prompt_tokens": 5,
                        "completion_tokens": 2,
                        "total_tokens": 7,
                    },
                },
            )

        with self._make_client(handler, base_url="https://gw.example.com/ogem") as client:
            resp = client.chat.completions.create(
                model=Models.GPT_6_2_ASTRA,
                messages=[{"role": "user", "content": "Hi"}],
            )
            self.assertEqual(resp.choices[0].message.content, "Hello!")
            self.assertEqual(resp.usage.total_tokens, 7)

        self.assertEqual(
            seen_urls,
            ["https://gw.example.com/ogem/v1/chat/completions"],
        )

    def test_typed_exceptions_not_swallowed(self):
        cases = [
            (
                401,
                {
                    "error": {
                        "message": "Invalid API key provided",
                        "type": "authentication_error",
                        "code": "invalid_api_key",
                    }
                },
                {},
                AuthenticationError,
            ),
            (
                429,
                {
                    "error": {
                        "message": "Rate limit reached",
                        "type": "rate_limit_error",
                        "code": "rate_limit_exceeded",
                    }
                },
                {"Retry-After": "12"},
                RateLimitError,
            ),
            (
                403,
                {
                    "error": {
                        "message": "Tenant quota exhausted",
                        "type": "tenant_error",
                        "tenant_id": "acme",
                    }
                },
                {},
                TenantError,
            ),
            (
                400,
                {
                    "error": {
                        "message": "Missing required field: messages",
                        "type": "invalid_request_error",
                        "code": "invalid_request",
                    }
                },
                {},
                ValidationError,
            ),
            (
                502,
                {
                    "error": {
                        "message": "Upstream provider error",
                        "type": "provider_error",
                    }
                },
                {},
                ProviderError,
            ),
            (
                418,
                {"error": {"message": "Teapot", "type": "custom_error"}},
                {},
                APIError,
            ),
        ]

        for status, body, headers, expected_exc in cases:
            with self.subTest(status=status, expected=expected_exc.__name__):
                def handler(_req, _status=status, _body=body, _headers=headers):
                    return httpx.Response(_status, json=_body, headers=_headers)

                with self._make_client(handler) as client:
                    with self.assertRaises(expected_exc) as ctx:
                        client.health()

                    err = ctx.exception
                    self.assertEqual(err.status_code, status)
                    if expected_exc is RateLimitError:
                        self.assertEqual(err.retry_after, 12)
                    if expected_exc is AuthenticationError:
                        self.assertEqual(err.error_code, "invalid_api_key")

    def test_streaming_chunks_and_stream_errors(self):
        chunk1 = json.dumps(
            {
                "id": "c1",
                "object": "chat.completion.chunk",
                "created": 1796720000,
                "model": Models.CLAUDE_SONNET_5_5,
                "choices": [
                    {"index": 0, "delta": {"role": "assistant", "content": "Hi "}, "finish_reason": None}
                ],
            }
        )
        chunk2 = json.dumps(
            {
                "id": "c2",
                "object": "chat.completion.chunk",
                "created": 1796720000,
                "model": Models.CLAUDE_SONNET_5_5,
                "choices": [
                    {"index": 0, "delta": {"content": "there"}, "finish_reason": "stop"}
                ],
            }
        )
        sse_body = f": keepalive\n\ndata: {chunk1}\n\ndata: {chunk2}\n\ndata: [DONE]\n\n"

        def ok_handler(_req):
            return httpx.Response(200, content=sse_body.encode("utf-8"))

        with self._make_client(ok_handler) as client:
            stream = client.chat.completions.create(
                model=Models.CLAUDE_SONNET_5_5,
                messages=[{"role": "user", "content": "Hello"}],
                stream=True,
            )
            text = "".join(c.choices[0].delta.content or "" for c in stream)
            self.assertEqual(text, "Hi there")

        def auth_fail_handler(_req):
            return httpx.Response(
                401,
                json={"error": {"message": "Bad token", "type": "authentication_error"}},
            )

        with self._make_client(auth_fail_handler) as client:
            with self.assertRaises(AuthenticationError):
                list(
                    client.chat.completions.create(
                        model=Models.CLAUDE_SONNET_5_5,
                        messages=[{"role": "user", "content": "Hello"}],
                        stream=True,
                    )
                )

    def test_async_client_prefix_and_typed_exception(self):
        async def run():
            seen: List[str] = []

            def handler(request: httpx.Request) -> httpx.Response:
                seen.append(str(request.url))
                if request.url.path.endswith("/health"):
                    return httpx.Response(
                        429,
                        json={"error": {"message": "Slow down", "type": "rate_limit_error"}},
                        headers={"Retry-After": "5"},
                    )
                return httpx.Response(
                    200,
                    json={
                        "id": "async-1",
                        "object": "chat.completion",
                        "created": 1796720000,
                        "model": Models.GEMINI_3_8_FLASH,
                        "choices": [
                            {
                                "index": 0,
                                "message": {"role": "assistant", "content": "Async ok"},
                                "finish_reason": "stop",
                            }
                        ],
                        "usage": {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
                    },
                )

            transport = httpx.MockTransport(handler)
            async with AsyncClient(
                base_url="https://gw.example.com/ogem",
                api_key="test-key",
                transport=transport,
            ) as client:
                resp = await client.chat.completions.create(
                    model=Models.GEMINI_3_8_FLASH,
                    messages=[{"role": "user", "content": "hi"}],
                )
                self.assertEqual(resp.choices[0].message.content, "Async ok")
                with self.assertRaises(RateLimitError) as ctx:
                    await client.health()
                self.assertEqual(ctx.exception.retry_after, 5)

            self.assertEqual(
                seen,
                [
                    "https://gw.example.com/ogem/v1/chat/completions",
                    "https://gw.example.com/ogem/health",
                ],
            )

        asyncio.run(run())


if __name__ == "__main__":
    unittest.main()
