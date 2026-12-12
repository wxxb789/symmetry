defmodule SymmetryControl.DatabaseAuth.AwsSigV4 do
  @moduledoc false

  @algorithm "AWS4-HMAC-SHA256"
  @unsigned_payload "UNSIGNED-PAYLOAD"

  @doc """
  Builds an AWS Signature Version 4 presigned query string for a GET request.

  The query string returned by this function is the complete token used as the
  PostgreSQL password for RDS IAM authentication.
  """
  @spec presign(map()) :: String.t()
  def presign(%{} = request) do
    amz_date = Calendar.strftime(request.datetime, "%Y%m%dT%H%M%SZ")
    date = Calendar.strftime(request.datetime, "%Y%m%d")
    scope = Enum.join([date, request.region, request.service, "aws4_request"], "/")

    query =
      [
        {"X-Amz-Algorithm", @algorithm},
        {"X-Amz-Credential", request.access_key_id <> "/" <> scope},
        {"X-Amz-Date", amz_date},
        {"X-Amz-Expires", Integer.to_string(request.expires)},
        {"X-Amz-SignedHeaders", "host"}
      ] ++ request.query ++ session_token_query(request)

    canonical_query = canonical_query(query)
    canonical_request = "GET\n#{request.path}\n#{canonical_query}\nhost:#{request.host}\n\nhost\n#{@unsigned_payload}"

    string_to_sign =
      Enum.join([@algorithm, amz_date, scope, sha256_hex(canonical_request)], "\n")

    signature =
      request.secret_access_key
      |> signing_key(date, request.region, request.service)
      |> hmac_hex(string_to_sign)

    canonical_query <> "&X-Amz-Signature=" <> signature
  end

  defp session_token_query(%{session_token: token}) when is_binary(token) and token != "" do
    [{"X-Amz-Security-Token", token}]
  end

  defp session_token_query(_request), do: []

  defp canonical_query(pairs) do
    pairs
    |> Enum.map(fn {key, value} -> {uri_encode(key), uri_encode(value)} end)
    |> Enum.sort()
    |> Enum.map_join("&", fn {key, value} -> key <> "=" <> value end)
  end

  defp signing_key(secret_access_key, date, region, service) do
    Enum.reduce([date, region, service, "aws4_request"], "AWS4" <> secret_access_key, fn step, key ->
      hmac(key, step)
    end)
  end

  defp hmac_hex(key, data), do: key |> hmac(data) |> Base.encode16(case: :lower)

  defp hmac(key, data), do: :crypto.mac(:hmac, :sha256, key, data)

  defp sha256_hex(data), do: :sha256 |> :crypto.hash(data) |> Base.encode16(case: :lower)

  defp uri_encode(value) do
    value
    |> :binary.bin_to_list()
    |> Enum.map(fn byte -> encode_byte(byte) end)
    |> IO.iodata_to_binary()
  end

  defp encode_byte(byte) when byte in ?A..?Z or byte in ?a..?z or byte in ?0..?9, do: byte

  defp encode_byte(byte) when byte in [?-, ?., ?_, ?~], do: byte

  defp encode_byte(byte), do: "%" <> Base.encode16(<<byte>>, case: :upper)
end
