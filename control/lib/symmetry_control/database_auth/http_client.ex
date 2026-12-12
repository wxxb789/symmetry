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
    request(:get, url, headers, [])
  end

  @spec post_form_json(String.t(), [{String.t(), String.t()}], [{String.t(), String.t()}]) ::
          {:ok, map()} | {:error, String.t()}
  def post_form_json(url, fields, headers) do
    request(:post, url, headers, form: fields)
  end

  defp request(method, url, headers, extra_options) do
    with :ok <- ensure_started() do
      options =
        [
          method: method,
          url: url,
          headers: headers,
          redirect: false,
          retry: false,
          decode_body: false,
          receive_timeout: @timeout,
          connect_options: [timeout: @timeout]
        ] ++ extra_options

      case Req.request(options) do
        {:ok, %Req.Response{status: status, body: response_body}} when status in 200..299 ->
          decode(response_body)

        {:ok, %Req.Response{status: status}} ->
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
    case Application.ensure_all_started(:req) do
      {:ok, _apps} -> :ok
      _other -> {:error, "token endpoint HTTP client is unavailable"}
    end
  end
end
