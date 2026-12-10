"""
Ogem Python SDK

Official Python client library for the Ogem AI proxy server.
Provides OpenAI-compatible API with advanced features like multi-tenancy,
intelligent caching, and enterprise security.

Example:
    ```python
    import ogem
    
    client = ogem.Client(
        base_url="http://localhost:8080",
        api_key="your-api-key",
        tenant_id="your-tenant-id"
    )
    
    response = client.chat.completions.create(
        model="gpt-6.2-astra",
        messages=[
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "Hello, world!"}
        ]
    )
    
    print(response.choices[0].message.content)
    ```
"""

__version__ = "1.3.0"
__author__ = "Ogem Team"
__email__ = "support@ogem.ai"

from .client import AsyncClient, Client
from .exceptions import (
    OgemError,
    APIError,
    AuthenticationError,
    CacheError,
    ConfigurationError,
    ConnectionError,
    ModelError,
    ProviderError,
    RateLimitError,
    StreamError,
    TenantError,
    TimeoutError,
    ValidationError
)
from .types import (
    ChatCompletion,
    ChatCompletionChunk,
    ChatCompletionMessage,
    ChatCompletionMessageParam,
    Choice,
    ChoiceDelta,
    Embedding,
    EmbeddingCreateParams,
    Model,
    Models,
    Usage,
    Function,
    FunctionCall,
    Tool,
    ToolCall,
    ResponseFormat
)

__all__ = [
    # Main clients
    "Client",
    "AsyncClient",
    
    # Exceptions
    "OgemError",
    "APIError",
    "AuthenticationError",
    "CacheError",
    "ConfigurationError",
    "ConnectionError",
    "ModelError",
    "ProviderError",
    "RateLimitError",
    "StreamError",
    "TenantError",
    "TimeoutError",
    "ValidationError",
    
    # Types & constants
    "ChatCompletion",
    "ChatCompletionChunk",
    "ChatCompletionMessage",
    "ChatCompletionMessageParam",
    "Choice",
    "ChoiceDelta",
    "Embedding",
    "EmbeddingCreateParams",
    "Model",
    "Models",
    "Usage",
    "Function",
    "FunctionCall",
    "Tool",
    "ToolCall",
    "ResponseFormat"
]