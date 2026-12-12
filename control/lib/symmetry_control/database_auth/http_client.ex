defmodule SymmetryControl.DatabaseAuth.HttpClient do
  @moduledoc false

  @timeout 5_000

  @doc """
  Performs a small JSON request for a cloud metadata or token endpoint.

  Only the HTTP status and a JSON object leave this module; request bodies, response
  bodies, URLs, and credentials never appear in error messages.
  """
  @spec get_json(String.t(), [{String.t(), String.t()}]) :: {:ok, map()} | {:error, String.t()}
  def get_json(url, headers) do
    request(:get, url, nil, headers)
  end

  @spec post_form_json(String.t(), [{String.t(), String.t()}], [{String.t(), String.t()}]) ::
          {:ok, map()} | {:error, String.t()}
  def post_form_json(url, fields, headers) do
    request(:post, url, URI.encode_query(fields), [{"content-type", "application/x-www-form-urlencoded"} | headers])
  end

  defp request(method, url, body, headers) do
    with :ok <- ensure_started(),
         {:ok, http_options} <- http_options(url) do
      http_headers = Enum.map(headers, fn {name, value} -> {to_charlist(name), to_charlist(value)} end)

      request =
        case method do
          :get -> {to_charlist(url), http_headers}
          :post -> {to_charlist(url), http_headers, ~c"application/x-www-form-urlencoded", body}
        end

      case :httpc.request(method, request, http_options, body_format: :binary) do
        {:ok, {{_version, status, _reason}, _headers, response_body}} when status in 200..299 ->
          decode(response_body)

        {:ok, {{_version, status, _reason}, _headers, _response_body}} ->
          {:error, "token endpoint returned HTTP #{status}"}

        {:error, _reason} ->
          {:error, "token endpoint request failed"}
      end
    end
  end

  defp decode(body) when is_binary(body) do
    case Jason.decode(body) do
      {:ok, map} when is_map(map) -> {:ok, map}
      _other -> {:error, "token endpoint response is not a JSON object"}
    end
  end

  defp decode(_body), do: {:error, "token endpoint response is not a JSON object"}

  defp ensure_started do
    with {:ok, _apps} <- Application.ensure_all_started(:inets),
         {:ok, _apps} <- Application.ensure_all_started(:ssl) do
      :ok
    else
      _other -> {:error, "token endpoint HTTP client is unavailable"}
    end
  end

  defp http_options(url) do
    options = [timeout: @timeout, connect_timeout: @timeout, autoredirect: false]

    if URI.parse(url).scheme == "https" do
      case system_ssl_options() do
        {:ok, ssl} -> {:ok, [ssl: ssl] ++ options}
        {:error, message} -> {:error, message}
      end
    else
      {:ok, options}
    end
  end

  defp system_ssl_options do
    cacerts = :public_key.cacerts_get()

    {:ok,
     [
       verify: :verify_peer,
       cacerts: cacerts,
       depth: 4,
       customize_hostname_check: [match_fun: :public_key.pkix_verify_hostname_match_fun(:https)]
     ]}
  rescue
    _error -> {:error, "system CA certificates are unavailable for the token endpoint"}
  end
end
