"""
Ogem Python SDK Client

Main client class for interacting with the Ogem AI proxy server.
"""

import json
import os
from typing import Dict, List, Optional, Union, Any, Iterator

import httpx

from .exceptions import (
    OgemError,
    APIError,
    AuthenticationError,
    ConnectionError,
    RateLimitError,
    StreamError,
    TenantError,
    TimeoutError,
    ValidationError,
    create_exception_from_response,
)
from .resources import (
    AsyncChat,
    AsyncEmbeddings,
    AsyncModels,
    Chat,
    Embeddings,
    Models,
)


def _join_url(base_url: str, path: str) -> str:
    """Join base URL and endpoint path without stripping base URL path prefixes."""
    return f"{base_url.rstrip('/')}/{path.lstrip('/')}"


def _parse_retry_after(response: httpx.Response) -> Optional[int]:
    """Parse numeric Retry-After header seconds when present."""
    header = response.headers.get("Retry-After")
    if not header:
        return None
    try:
        return int(float(header.strip()))
    except ValueError:
        return None


def _parse_error_payload(response: httpx.Response) -> Dict[str, Any]:
    """Parse an OpenAI-style JSON error envelope or plain response body."""
    try:
        data = response.json()
        if isinstance(data, dict):
            if isinstance(data.get("error"), dict):
                return data["error"]
            if isinstance(data.get("error"), str):
                return {"message": data["error"]}
            return data
        return {"message": str(data)}
    except (ValueError, json.JSONDecodeError):
        return {"message": response.text or f"HTTP {response.status_code}"}


class Client:
    """
    Main Ogem client for making API requests.
    
    Args:
        base_url: The base URL of the Ogem server
        api_key: API key for authentication
        tenant_id: Optional tenant ID for multi-tenant environments
        timeout: Request timeout in seconds (default: 30)
        max_retries: Maximum number of retries for failed requests (default: 3)
        debug: Enable debug logging (default: False)
    
    Example:
        ```python
        client = ogem.Client(
            base_url="http://localhost:8080",
            api_key="your-api-key",
            tenant_id="your-tenant-id"
        )
        ```
    """
    
    def __init__(
        self,
        *,
        base_url: Optional[str] = None,
        api_key: Optional[str] = None,
        tenant_id: Optional[str] = None,
        timeout: float = 30.0,
        max_retries: int = 3,
        debug: bool = False,
        **kwargs
    ):
        resolved_base_url = base_url if base_url is not None else os.environ.get("OGEM_BASE_URL", "")
        resolved_api_key = api_key if api_key is not None else os.environ.get("OGEM_API_KEY", "")
        resolved_tenant_id = tenant_id if tenant_id is not None else os.environ.get("OGEM_TENANT_ID")

        if not resolved_base_url:
            raise ValueError("base_url is required")
        if not resolved_api_key:
            raise ValueError("api_key is required")
        
        self.base_url = resolved_base_url.rstrip("/")
        self.api_key = resolved_api_key
        self.tenant_id = resolved_tenant_id
        self.max_retries = max_retries
        self.debug = debug
        
        # Create HTTP client
        self._client = httpx.Client(
            timeout=timeout,
            **kwargs
        )
        
        # Initialize resources
        self.chat = Chat(self)
        self.embeddings = Embeddings(self)
        self.models = Models(self)
    
    def _get_headers(self) -> Dict[str, str]:
        """Get default headers for requests."""
        headers = {
            "Authorization": f"Bearer {self.api_key}",
            "Content-Type": "application/json",
            "User-Agent": f"ogem-python/{self.__module__.split('.')[0]}",
        }
        
        if self.tenant_id:
            headers["X-Tenant-ID"] = self.tenant_id
        
        return headers
    
    def _make_request(
        self,
        method: str,
        endpoint: str,
        *,
        json_data: Optional[Dict[str, Any]] = None,
        params: Optional[Dict[str, Any]] = None,
        stream: bool = False
    ) -> Union[Dict[str, Any], Iterator[str]]:
        """
        Make an HTTP request to the Ogem API.
        
        Args:
            method: HTTP method (GET, POST, etc.)
            endpoint: API endpoint (relative to base_url)
            json_data: JSON data to send in request body
            params: Query parameters
            stream: Whether to stream the response
            
        Returns:
            Response data or stream iterator
        """
        url = _join_url(self.base_url, endpoint)
        headers = self._get_headers()
        
        if stream:
            headers["Accept"] = "text/event-stream"
            headers["Cache-Control"] = "no-cache"
        
        if self.debug:
            print(f"DEBUG: {method} {url}")
            if json_data:
                print(f"DEBUG: Request body: {json.dumps(json_data, indent=2)}")
        
        try:
            if stream:
                response_stream = self._client.stream(
                    method=method,
                    url=url,
                    headers=headers,
                    json=json_data,
                    params=params
                )
                return self._handle_stream_response(response_stream)

            response = self._client.request(
                method=method,
                url=url,
                headers=headers,
                json=json_data,
                params=params
            )
        except OgemError:
            raise
        except httpx.TimeoutException as e:
            raise TimeoutError("Request timed out") from e
        except httpx.ConnectError as e:
            raise ConnectionError("Failed to connect to Ogem server") from e
        except httpx.HTTPError as e:
            raise OgemError(f"Request failed: {e}") from e

        return self._handle_response(response)
    
    def _handle_response(self, response: httpx.Response) -> Dict[str, Any]:
        """Handle non-streaming HTTP response."""
        if self.debug:
            print(f"DEBUG: Response status: {response.status_code}")
        
        if 200 <= response.status_code < 300:
            if not response.content:
                return {}
            return response.json()

        error_data = self._parse_error_response(response)
        raise create_exception_from_response(
            response.status_code,
            error_data,
            default_message=f"HTTP {response.status_code}",
            retry_after=_parse_retry_after(response),
        )
    
    def _handle_stream_response(self, response_stream) -> Iterator[str]:
        """Handle streaming HTTP response."""
        try:
            with response_stream as response:
                if response.status_code < 200 or response.status_code >= 300:
                    response.read()
                    self._handle_response(response)

                for line in response.iter_lines():
                    if not line or line.startswith(":"):
                        continue
                    if line.startswith("data:"):
                        data = line[5:].strip()
                        if data == "[DONE]":
                            break
                        if data:
                            yield data
        except OgemError:
            raise
        except httpx.TimeoutException as e:
            raise TimeoutError("Stream timed out") from e
        except httpx.ConnectError as e:
            raise ConnectionError("Stream connection failed") from e
        except httpx.HTTPError as e:
            raise StreamError(str(e)) from e
    
    def _parse_error_response(self, response: httpx.Response) -> Dict[str, Any]:
        """Parse error response from API."""
        return _parse_error_payload(response)
    
    def health(self) -> Dict[str, Any]:
        """
        Check the health status of the Ogem server.
        
        Returns:
            Health status information
        """
        return self._make_request("GET", "/health")
    
    def stats(self) -> Dict[str, Any]:
        """
        Get server statistics (requires appropriate permissions).
        
        Returns:
            Server statistics
        """
        return self._make_request("GET", "/stats")
    
    def cache_stats(self) -> Dict[str, Any]:
        """
        Get cache statistics (requires appropriate permissions).
        
        Returns:
            Cache statistics
        """
        return self._make_request("GET", "/cache/stats")
    
    def tenant_usage(self, tenant_id: Optional[str] = None) -> Dict[str, Any]:
        """
        Get tenant usage metrics (requires appropriate permissions).
        
        Args:
            tenant_id: Tenant ID (uses client's tenant_id if not provided)
            
        Returns:
            Tenant usage metrics
        """
        if not tenant_id:
            tenant_id = self.tenant_id
        if not tenant_id:
            raise ValueError("tenant_id is required")
        
        return self._make_request("GET", f"/tenants/{tenant_id}/usage")
    
    def clear_cache(self) -> Dict[str, Any]:
        """
        Clear all cache entries (requires appropriate permissions).
        
        Returns:
            Success message
        """
        return self._make_request("POST", "/cache/clear")
    
    def clear_tenant_cache(self, tenant_id: Optional[str] = None) -> Dict[str, Any]:
        """
        Clear cache for a specific tenant (requires appropriate permissions).
        
        Args:
            tenant_id: Tenant ID (uses client's tenant_id if not provided)
            
        Returns:
            Success message
        """
        if not tenant_id:
            tenant_id = self.tenant_id
        if not tenant_id:
            raise ValueError("tenant_id is required")
        
        return self._make_request("POST", f"/cache/clear/tenant/{tenant_id}")
    
    def set_tenant_id(self, tenant_id: str) -> None:
        """
        Update the tenant ID for subsequent requests.
        
        Args:
            tenant_id: New tenant ID
        """
        self.tenant_id = tenant_id
    
    def set_debug(self, debug: bool) -> None:
        """
        Enable or disable debug logging.
        
        Args:
            debug: Whether to enable debug logging
        """
        self.debug = debug
    
    def close(self) -> None:
        """Close the HTTP client."""
        self._client.close()
    
    def __enter__(self):
        return self
    
    def __exit__(self, exc_type, exc_val, exc_tb):
        self.close()


class AsyncClient:
    """
    Async version of the Ogem client.
    
    Similar to the sync client but uses httpx.AsyncClient for async operations.
    """
    
    def __init__(
        self,
        *,
        base_url: Optional[str] = None,
        api_key: Optional[str] = None,
        tenant_id: Optional[str] = None,
        timeout: float = 30.0,
        max_retries: int = 3,
        debug: bool = False,
        **kwargs
    ):
        resolved_base_url = base_url if base_url is not None else os.environ.get("OGEM_BASE_URL", "")
        resolved_api_key = api_key if api_key is not None else os.environ.get("OGEM_API_KEY", "")
        resolved_tenant_id = tenant_id if tenant_id is not None else os.environ.get("OGEM_TENANT_ID")

        if not resolved_base_url:
            raise ValueError("base_url is required")
        if not resolved_api_key:
            raise ValueError("api_key is required")
        
        self.base_url = resolved_base_url.rstrip("/")
        self.api_key = resolved_api_key
        self.tenant_id = resolved_tenant_id
        self.max_retries = max_retries
        self.debug = debug
        
        # Create async HTTP client
        self._client = httpx.AsyncClient(
            timeout=timeout,
            **kwargs
        )

        # Initialize async resources
        self.chat = AsyncChat(self)
        self.embeddings = AsyncEmbeddings(self)
        self.models = AsyncModels(self)
    
    def _get_headers(self) -> Dict[str, str]:
        """Get default headers for requests."""
        headers = {
            "Authorization": f"Bearer {self.api_key}",
            "Content-Type": "application/json",
            "User-Agent": f"ogem-python-async/{self.__module__.split('.')[0]}",
        }
        
        if self.tenant_id:
            headers["X-Tenant-ID"] = self.tenant_id
        
        return headers
    
    async def _make_request(
        self,
        method: str,
        endpoint: str,
        *,
        json_data: Optional[Dict[str, Any]] = None,
        params: Optional[Dict[str, Any]] = None
    ) -> Dict[str, Any]:
        """Make an async HTTP request to the Ogem API."""
        url = _join_url(self.base_url, endpoint)
        headers = self._get_headers()
        
        if self.debug:
            print(f"DEBUG: {method} {url}")
            if json_data:
                print(f"DEBUG: Request body: {json.dumps(json_data, indent=2)}")
        
        try:
            response = await self._client.request(
                method=method,
                url=url,
                headers=headers,
                json=json_data,
                params=params
            )
        except OgemError:
            raise
        except httpx.TimeoutException as e:
            raise TimeoutError("Request timed out") from e
        except httpx.ConnectError as e:
            raise ConnectionError("Failed to connect to Ogem server") from e
        except httpx.HTTPError as e:
            raise OgemError(f"Request failed: {e}") from e

        return self._handle_response(response)
    
    def _handle_response(self, response: httpx.Response) -> Dict[str, Any]:
        """Handle HTTP response (same as sync client)."""
        if self.debug:
            print(f"DEBUG: Response status: {response.status_code}")
        
        if 200 <= response.status_code < 300:
            if not response.content:
                return {}
            return response.json()

        error_data = self._parse_error_response(response)
        raise create_exception_from_response(
            response.status_code,
            error_data,
            default_message=f"HTTP {response.status_code}",
            retry_after=_parse_retry_after(response),
        )
    
    def _parse_error_response(self, response: httpx.Response) -> Dict[str, Any]:
        """Parse error response from API."""
        return _parse_error_payload(response)
    
    async def health(self) -> Dict[str, Any]:
        """Check the health status of the Ogem server."""
        return await self._make_request("GET", "/health")
    
    async def stats(self) -> Dict[str, Any]:
        """Get server statistics."""
        return await self._make_request("GET", "/stats")
    
    async def cache_stats(self) -> Dict[str, Any]:
        """Get cache statistics."""
        return await self._make_request("GET", "/cache/stats")
    
    async def tenant_usage(self, tenant_id: Optional[str] = None) -> Dict[str, Any]:
        """Get tenant usage metrics."""
        if not tenant_id:
            tenant_id = self.tenant_id
        if not tenant_id:
            raise ValueError("tenant_id is required")
        
        return await self._make_request("GET", f"/tenants/{tenant_id}/usage")
    
    def set_tenant_id(self, tenant_id: str) -> None:
        """Update the tenant ID for subsequent requests."""
        self.tenant_id = tenant_id
    
    def set_debug(self, debug: bool) -> None:
        """Enable or disable debug logging."""
        self.debug = debug
    
    async def close(self) -> None:
        """Close the async HTTP client."""
        await self._client.aclose()
    
    async def __aenter__(self):
        return self
    
    async def __aexit__(self, exc_type, exc_val, exc_tb):
        await self.close()