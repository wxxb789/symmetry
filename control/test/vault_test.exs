defmodule SymmetryControl.VaultTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Vault

  @key_a :binary.copy(<<0xA1>>, 32)
  @key_b :binary.copy(<<0xB2>>, 32)

  test "each ring entry has its own stable ciphertext tag and ids are unique" do
    ciphers = Vault.ciphers!(primary: %{id: "key-a", key: @key_a}, retired: [%{id: "key-b", key: @key_b}])

    assert Enum.map(ciphers, fn {_label, {_module, opts}} -> opts[:tag] end) ==
             ["AES.GCM.V1.key-a", "AES.GCM.V1.key-b"]

    assert_raise ArgumentError, ~r/unique/, fn ->
      Vault.ciphers!(primary: %{id: "same", key: @key_a}, retired: [%{id: "same", key: @key_b}])
    end
  end

  test "rotation keeps old ciphertext readable and new writes round-trip" do
    old = %{ciphers: Vault.ciphers!(primary: %{id: "key-a", key: @key_a})}
    rotated = %{ciphers: Vault.ciphers!(primary: %{id: "key-b", key: @key_b}, retired: [%{id: "key-a", key: @key_a}])}

    for ciphertext <- [Cloak.Vault.encrypt!(old, "secret"), Cloak.Vault.encrypt!(rotated, "secret")] do
      assert {:ok, "secret"} = Cloak.Vault.decrypt(rotated, ciphertext)
    end
  end

  test "an invalid entry reports id status and byte count, never key bytes" do
    secret = "SUPER_SECRET_32_BYTE_VAULT_KEY!!"

    for {entry, expected} <- [
          {%{id: "", key: secret}, ["missing/empty id", "key_bytes=32"]},
          {%{id: "short", key: binary_part(secret, 0, 12)}, [~s(id="short"), "key_bytes=12"]},
          {%{secret: secret}, ["require a %{id: id, key: key} map"]}
        ] do
      message = assert_raise(ArgumentError, fn -> Vault.ciphers!(primary: entry) end).message
      for part <- expected, do: assert(message =~ part)
      refute message =~ "SUPER_SECRET"
    end
  end
end
