defmodule SymmetryControl.Vault do
  @moduledoc """
  Cloak vault with an ordered AES-256-GCM key ring.

  The first configured key encrypts new ciphertext; retired keys decrypt only so
  historical backups and rows remain readable across a rotation.
  """

  use Cloak.Vault, otp_app: :symmetry_control

  @impl GenServer
  def init(config) do
    keys = Application.get_env(:symmetry_control, :vault_keys, [])

    ciphers =
      [primary: Keyword.fetch!(keys, :primary)] ++
        Enum.with_index(Keyword.get(keys, :retired, []), 1)

    ciphers =
      Enum.map(ciphers, fn {label, key} ->
        {label, {Cloak.Ciphers.AES.GCM, tag: "AES.GCM.V1", key: key, iv_length: 12}}
      end)

    {:ok, Keyword.put(config, :ciphers, ciphers)}
  end
end

defmodule SymmetryControl.Vault.Binary do
  @moduledoc false
  use Cloak.Ecto.Binary, vault: SymmetryControl.Vault
end
