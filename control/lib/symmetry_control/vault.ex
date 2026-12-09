defmodule SymmetryControl.Vault do
  @moduledoc """
  Cloak vault with an ordered AES-256-GCM key ring and stable ciphertext key ids.

  Every key carries an explicit, non-secret id in its ciphertext tag. Cloak selects a
  decrypting cipher by tag alone, so identical tags would strand ciphertext written by a
  retired key after rotation. The first configured key encrypts new ciphertext; retired
  keys decrypt only.
  """

  use Cloak.Vault, otp_app: :symmetry_control

  @impl GenServer
  def init(config) do
    {:ok, Keyword.put(config, :ciphers, ciphers!(Application.get_env(:symmetry_control, :vault_keys, [])))}
  end

  @doc "Builds the ordered cipher list from a `%{id:, key:}` primary and retired entries."
  def ciphers!(keys) do
    primary = keys |> Keyword.fetch!(:primary) |> entry!()
    retired = keys |> Keyword.get(:retired, []) |> Enum.map(&entry!/1)

    [primary | retired]
    |> Enum.map(fn %{id: id, key: key} -> {id, cipher(id, key)} end)
    |> ensure_unique_ids!()
  end

  defp entry!(%{id: id, key: key}) when is_binary(id) and id != "" and byte_size(key) == 32, do: %{id: id, key: key}

  defp entry!(other) do
    raise ArgumentError, "vault key entries require a non-empty id and a 32-byte key: #{inspect(other)}"
  end

  defp cipher(id, key) do
    {Cloak.Ciphers.AES.GCM, tag: "AES.GCM.V1." <> id, key: key, iv_length: 12}
  end

  defp ensure_unique_ids!(ciphers) do
    ids = Enum.map(ciphers, &elem(&1, 0))
    if length(Enum.uniq(ids)) != length(ids), do: raise(ArgumentError, "vault key ids must be unique")
    ciphers
  end
end

defmodule SymmetryControl.Vault.Binary do
  @moduledoc false
  use Cloak.Ecto.Binary, vault: SymmetryControl.Vault
end
