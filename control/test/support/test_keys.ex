defmodule SymmetryControl.TestKeys do
  @moduledoc false

  @kid "symmetry-test-key"

  def generate do
    private_key = :public_key.generate_key({:rsa, 2048, 65_537})
    pem = :RSAPrivateKey |> :public_key.pem_entry_encode(private_key) |> then(&:public_key.pem_encode([&1]))

    jwk = %{
      "kty" => "RSA",
      "kid" => @kid,
      "use" => "sig",
      "alg" => "RS256",
      "n" => Base.url_encode64(:binary.encode_unsigned(elem(private_key, 2)), padding: false),
      "e" => Base.url_encode64(:binary.encode_unsigned(elem(private_key, 3)), padding: false)
    }

    %{pem: pem, jwk: jwk, kid: @kid}
  end

  def sign(%{pem: pem}, claims) do
    signer = Joken.Signer.create("RS256", %{"pem" => pem}, %{"kid" => @kid})
    {:ok, token, _claims} = Joken.encode_and_sign(claims, signer)
    token
  end
end
