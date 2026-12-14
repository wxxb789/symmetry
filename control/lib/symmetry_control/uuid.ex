defmodule SymmetryControl.UUID do
  @moduledoc """
  The single UUID cast/dump/load boundary for control-plane tables.
  """

  @canonical ~r/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/

  @spec cast(term()) :: {:ok, String.t()} | :error
  def cast(value), do: Ecto.UUID.cast(value)

  @doc "Casts a UUID string or raises `ArgumentError`, for call sites that require one."
  @spec cast!(term()) :: String.t()
  def cast!(value) do
    case Ecto.UUID.cast(value) do
      {:ok, uuid} -> uuid
      :error -> raise ArgumentError, "invalid UUID #{inspect(value)}"
    end
  end

  @doc "Strict canonical (lowercase) UUID cast, rejecting non-canonical spellings."
  @spec canonical_cast(term()) :: {:ok, String.t()} | :error
  def canonical_cast(value) when is_binary(value) do
    if Regex.match?(@canonical, value), do: Ecto.UUID.cast(value), else: :error
  end

  def canonical_cast(_value), do: :error

  @doc "Dumps a strictly canonical UUID, returning `:error` for any other spelling."
  @spec dump_canonical(term()) :: {:ok, <<_::128>>} | :error
  def dump_canonical(value) do
    with {:ok, uuid} <- canonical_cast(value), do: Ecto.UUID.dump(uuid)
  end

  @spec dump(nil) :: nil
  def dump(nil), do: nil
  def dump(<<_::128>> = value), do: value
  def dump(value) when is_binary(value), do: Ecto.UUID.dump!(value)

  @spec dump!(String.t()) :: <<_::128>>
  def dump!(value), do: Ecto.UUID.dump!(value)

  @doc "Dumps a UUID, returning nil for a malformed value."
  @spec dump_or_nil(term()) :: <<_::128>> | nil
  def dump_or_nil(nil), do: nil
  def dump_or_nil(<<_::128>> = value), do: value

  def dump_or_nil(value) when is_binary(value) do
    case Ecto.UUID.dump(value) do
      {:ok, binary} -> binary
      :error -> nil
    end
  end

  def dump_or_nil(_value), do: nil

  @spec string(nil) :: nil
  def string(nil), do: nil
  def string(<<_::128>> = value), do: Ecto.UUID.load!(value)
  def string(value) when is_binary(value), do: value
end
