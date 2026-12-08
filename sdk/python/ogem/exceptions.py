"""
Exception classes for the Ogem Python SDK.

This module defines all the custom exceptions that can be raised
by the SDK when interacting with the Ogem API.
"""

from typing import Optional, Any, Dict


class OgemError(Exception):
    """Base exception class for all Ogem SDK errors."""
    
    def __init__(self, message: str):
        self.message = message
        super().__init__(message)


class APIError(OgemError):
    """
    Exception raised when the API returns an error response.
    
    Attributes:
        message: The error message
        status_code: HTTP status code
        error_type: The type of error returned by the API
        error_code: Optional error code
        details: Additional error details
    """
    
    def __init__(
        self,
        message: str,
        status_code: Optional[int] = None,
        error_type: Optional[str] = None,
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None
    ):
        self.status_code = status_code
        self.error_type = error_type
        self.error_code = error_code
        self.details = details or {}
        
        # Create comprehensive error message
        full_message = message
        if status_code:
            full_message = f"[{status_code}] {full_message}"
        if error_type:
            full_message = f"{error_type}: {full_message}"
        if error_code:
            full_message = f"{full_message} (code: {error_code})"
        
        super().__init__(full_message)


class AuthenticationError(APIError):
    """
    Exception raised when authentication fails.
    
    This typically happens when:
    - The API key is invalid or missing
    - The API key has expired
    - The API key doesn't have the required permissions
    """
    
    def __init__(
        self,
        message: str = "Authentication failed",
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None,
    ):
        super().__init__(
            message=message,
            status_code=401,
            error_type="authentication_error",
            error_code=error_code,
            details=details,
        )


class RateLimitError(APIError):
    """
    Exception raised when rate limits are exceeded.
    
    This happens when:
    - Too many requests are made in a short time period
    - Token limits are exceeded
    - Cost limits are exceeded
    - Concurrent request limits are exceeded
    
    Attributes:
        retry_after: Number of seconds to wait before retrying (if provided)
        limit_type: Type of limit that was exceeded
    """
    
    def __init__(
        self,
        message: str = "Rate limit exceeded",
        retry_after: Optional[int] = None,
        limit_type: Optional[str] = None,
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None,
    ):
        merged_details = dict(details or {})
        merged_details.update({
            "retry_after": retry_after,
            "limit_type": limit_type,
        })
        super().__init__(
            message=message,
            status_code=429,
            error_type="rate_limit_error",
            error_code=error_code,
            details=merged_details,
        )
        self.retry_after = retry_after
        self.limit_type = limit_type


class TenantError(APIError):
    """
    Exception raised when there are tenant-related errors.
    
    This happens when:
    - The tenant ID is invalid or not found
    - The tenant is suspended or deleted
    - The tenant has exceeded its limits
    - The user doesn't have access to the tenant
    """
    
    def __init__(
        self,
        message: str,
        tenant_id: Optional[str] = None,
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None,
    ):
        merged_details = dict(details or {})
        if tenant_id is not None:
            merged_details["tenant_id"] = tenant_id
        super().__init__(
            message=message,
            status_code=403,
            error_type="tenant_error",
            error_code=error_code,
            details=merged_details,
        )
        self.tenant_id = tenant_id


class ValidationError(APIError):
    """
    Exception raised when request validation fails.
    
    This happens when:
    - Required fields are missing
    - Field values are invalid
    - The request format is incorrect
    - Model or provider constraints are violated
    
    Attributes:
        field_errors: Dictionary of field-specific errors
    """
    
    def __init__(
        self,
        message: str = "Validation error",
        field_errors: Optional[Dict[str, Any]] = None,
        status_code: int = 422,
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None,
    ):
        merged_details = dict(details or {})
        merged_details["field_errors"] = field_errors or {}
        super().__init__(
            message=message,
            status_code=status_code,
            error_type="validation_error",
            error_code=error_code,
            details=merged_details,
        )
        self.field_errors = field_errors or {}


class ModelError(APIError):
    """
    Exception raised when there are model-related errors.
    
    This happens when:
    - The requested model is not available
    - The model doesn't support the requested feature
    - The model is temporarily unavailable
    - Model-specific limits are exceeded
    """
    
    def __init__(
        self,
        message: str,
        model_id: Optional[str] = None,
        status_code: Optional[int] = 404,
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None,
    ):
        merged_details = dict(details or {})
        if model_id is not None:
            merged_details["model_id"] = model_id
        super().__init__(
            message=message,
            status_code=status_code,
            error_type="model_error",
            error_code=error_code,
            details=merged_details,
        )
        self.model_id = model_id


class ProviderError(APIError):
    """
    Exception raised when there are provider-related errors.
    
    This happens when:
    - The AI provider is unavailable
    - Provider-specific errors occur
    - Provider rate limits are hit
    - Provider authentication fails
    """
    
    def __init__(
        self,
        message: str,
        provider: Optional[str] = None,
        status_code: Optional[int] = 502,
        error_code: Optional[str] = None,
        details: Optional[Dict[str, Any]] = None,
    ):
        merged_details = dict(details or {})
        if provider is not None:
            merged_details["provider"] = provider
        super().__init__(
            message=message,
            status_code=status_code,
            error_type="provider_error",
            error_code=error_code,
            details=merged_details,
        )
        self.provider = provider


class CacheError(OgemError):
    """
    Exception raised when there are cache-related errors.
    
    This happens when:
    - Cache operations fail
    - Cache is unavailable
    - Cache configuration is invalid
    """
    
    def __init__(self, message: str):
        super().__init__(f"Cache error: {message}")


class StreamError(OgemError):
    """
    Exception raised when streaming operations fail.
    
    This happens when:
    - Stream connection is lost
    - Stream data is corrupted
    - Stream parsing fails
    """
    
    def __init__(self, message: str):
        super().__init__(f"Stream error: {message}")


class TimeoutError(OgemError):
    """
    Exception raised when requests timeout.
    
    This happens when:
    - Request takes longer than the configured timeout
    - Connection timeout occurs
    - Read timeout occurs
    """
    
    def __init__(self, message: str = "Request timed out"):
        super().__init__(message)


class ConnectionError(OgemError):
    """
    Exception raised when connection to the Ogem server fails.
    
    This happens when:
    - Cannot connect to the server
    - Network issues occur
    - DNS resolution fails
    """
    
    def __init__(self, message: str = "Failed to connect to Ogem server"):
        super().__init__(message)


class ConfigurationError(OgemError):
    """
    Exception raised when there are configuration errors.
    
    This happens when:
    - Required configuration is missing
    - Configuration values are invalid
    - Conflicting configuration options
    """
    
    def __init__(self, message: str):
        super().__init__(f"Configuration error: {message}")


# Exception mapping for HTTP status codes
STATUS_CODE_TO_EXCEPTION = {
    400: ValidationError,
    401: AuthenticationError,
    403: TenantError,  # May be overridden based on error type
    404: ModelError,   # Usually model not found
    422: ValidationError,
    429: RateLimitError,
    500: ProviderError,  # Usually provider issues
    502: ProviderError,
    503: ProviderError,
    504: TimeoutError,
}


def create_exception_from_response(
    status_code: int,
    error_data: Dict[str, Any],
    default_message: str = "API request failed",
    retry_after: Optional[int] = None,
) -> OgemError:
    """
    Create an appropriate exception based on an HTTP status code and OpenAI-style
    JSON error envelope or plain error dictionary.
    
    Args:
        status_code: HTTP status code
        error_data: Error payload from the API response (envelope or inner error dict)
        default_message: Default message if none provided
        retry_after: Optional Retry-After value parsed from response headers
        
    Returns:
        Appropriate OgemError subclass instance
    """
    payload: Dict[str, Any] = error_data
    if isinstance(error_data, dict) and isinstance(error_data.get("error"), dict):
        payload = error_data["error"]
    elif not isinstance(error_data, dict):
        payload = {"message": str(error_data)}

    message = payload.get("message") or default_message
    error_type = str(payload.get("type") or "")
    error_code = payload.get("code")
    if error_code is not None:
        error_code = str(error_code)
    lower_type = error_type.lower()
    lower_msg = str(message).lower()

    if status_code == 401 or "authentication" in lower_type:
        return AuthenticationError(message, error_code=error_code, details=payload)

    if status_code == 429 or "rate_limit" in lower_type or "rate limit" in lower_msg:
        resolved_retry = retry_after if retry_after is not None else payload.get("retry_after")
        limit_type = payload.get("limit_type")
        return RateLimitError(
            message,
            retry_after=resolved_retry,
            limit_type=limit_type,
            error_code=error_code,
            details=payload,
        )

    if status_code == 403:
        if "tenant" in lower_type or "tenant" in lower_msg:
            return TenantError(
                message,
                tenant_id=payload.get("tenant_id"),
                error_code=error_code,
                details=payload,
            )
        return APIError(
            message=message,
            status_code=status_code,
            error_type=error_type or "permission_error",
            error_code=error_code,
            details=payload,
        )

    if "tenant" in lower_type:
        return TenantError(
            message,
            tenant_id=payload.get("tenant_id"),
            error_code=error_code,
            details=payload,
        )

    if status_code in (400, 422) or "validation" in lower_type:
        if "model" in lower_type:
            return ModelError(
                message,
                model_id=payload.get("model_id"),
                status_code=status_code,
                error_code=error_code,
                details=payload,
            )
        return ValidationError(
            message,
            field_errors=payload.get("field_errors"),
            status_code=status_code,
            error_code=error_code,
            details=payload,
        )

    if status_code == 404 or "model" in lower_type:
        if "model" in lower_type or "model" in lower_msg:
            return ModelError(
                message,
                model_id=payload.get("model_id"),
                status_code=status_code,
                error_code=error_code,
                details=payload,
            )
        return APIError(
            message=message,
            status_code=status_code,
            error_type=error_type or "not_found_error",
            error_code=error_code,
            details=payload,
        )

    if status_code == 504:
        return TimeoutError(message)

    if status_code in (500, 502, 503) or "provider" in lower_type:
        return ProviderError(
            message,
            provider=payload.get("provider"),
            status_code=status_code,
            error_code=error_code,
            details=payload,
        )

    return APIError(
        message=message,
        status_code=status_code,
        error_type=error_type or "api_error",
        error_code=error_code,
        details=payload,
    )


# Retry utilities
def is_retryable_error(error: Exception) -> bool:
    """
    Determine if an error is retryable.
    
    Args:
        error: The exception to check
        
    Returns:
        True if the error is retryable, False otherwise
    """
    if isinstance(error, RateLimitError):
        return True
    elif isinstance(error, APIError):
        # Retry on server errors
        return error.status_code is not None and error.status_code >= 500
    elif isinstance(error, (TimeoutError, ConnectionError)):
        return True
    
    return False


def get_retry_delay(error: Exception, attempt: int, base_delay: float = 1.0) -> float:
    """
    Calculate the delay before retrying a failed request.
    
    Args:
        error: The exception that occurred
        attempt: The current attempt number (1-based)
        base_delay: Base delay in seconds
        
    Returns:
        Delay in seconds before retry
    """
    if isinstance(error, RateLimitError) and error.retry_after:
        return float(error.retry_after)
    
    # Exponential backoff with jitter
    import random
    delay = base_delay * (2 ** (attempt - 1))
    jitter = random.uniform(0, 0.1) * delay
    return delay + jitter