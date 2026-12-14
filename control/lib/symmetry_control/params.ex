defmodule SymmetryControl.Params do
  @moduledoc """
  External parameter normalization for HTTP bodies, channel frames, and domain commands.

  Callers hand in string-keyed JSON maps or atom-keyed domain attributes; these helpers
  read either spelling and reject integral JSON numbers that cannot round-trip exactly.
  """

  @max_exact_integer 9_007_199_254_740_991
  @max_pg_int 2_147_483_647

  @spec get(map(), atom(), term()) :: term()
  def get(map, key, default \\ nil) when is_map(map) do
    Map.get(map, key, Map.get(map, Atom.to_string(key), default))
  end

  @spec exact_integer(term(), integer()) :: {:ok, integer()} | :error
  def exact_integer(value, min) when is_integer(value) and value >= min and value <= @max_exact_integer, do: {:ok, value}

  def exact_integer(value, min) when is_float(value) do
    truncated = trunc(value)

    if truncated == value and truncated >= min and truncated <= @max_exact_integer do
      {:ok, truncated}
    else
      :error
    end
  end

  def exact_integer(_value, _min), do: :error

  @spec parse_pg_pos_int(term(), pos_integer()) :: {:ok, pos_integer()} | {:error, :invalid_param}
  def parse_pg_pos_int(nil, default), do: {:ok, default}
  def parse_pg_pos_int("", default), do: {:ok, default}

  def parse_pg_pos_int(value, _default) when is_integer(value) do
    if value >= 1 and value <= @max_pg_int, do: {:ok, value}, else: {:error, :invalid_param}
  end

  def parse_pg_pos_int(value, _default) when is_binary(value) do
    case Integer.parse(String.trim(value)) do
      {n, ""} when n >= 1 and n <= @max_pg_int -> {:ok, n}
      _ -> {:error, :invalid_param}
    end
  end

  def parse_pg_pos_int(_, _default), do: {:error, :invalid_param}

  @spec parse_non_neg_int(term(), non_neg_integer()) :: {:ok, non_neg_integer()} | {:error, :invalid_param}
  def parse_non_neg_int(nil, default), do: {:ok, default}
  def parse_non_neg_int("", default), do: {:ok, default}

  def parse_non_neg_int(value, _default) when is_integer(value) do
    if value >= 0 and value <= @max_pg_int, do: {:ok, value}, else: {:error, :invalid_param}
  end

  def parse_non_neg_int(value, _default) when is_binary(value) do
    case Integer.parse(String.trim(value)) do
      {n, ""} when n >= 0 and n <= @max_pg_int -> {:ok, n}
      _ -> {:error, :invalid_param}
    end
  end

  def parse_non_neg_int(_, _default), do: {:error, :invalid_param}

  @spec iso8601(term()) :: String.t() | nil
  def iso8601(nil), do: nil
  def iso8601(%DateTime{} = value), do: DateTime.to_iso8601(value)
  def iso8601(other), do: to_string(other)
end
