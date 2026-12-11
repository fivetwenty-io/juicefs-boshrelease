require 'rspec'
require 'yaml'
require 'json'
require 'bosh/template/test'

FAKE_CERT = "-----BEGIN CERTIFICATE-----\nMIIBfake\n-----END CERTIFICATE-----\n".freeze
FAKE_KEY  = "-----BEGIN PRIVATE KEY-----\nMIIBfake\n-----END PRIVATE KEY-----\n".freeze
FAKE_CA   = "-----BEGIN CERTIFICATE-----\nMIIBfakeca\n-----END CERTIFICATE-----\n".freeze

# Obviously symbolic placeholders, built from the property names.
SECRETS = {
  'meta_password'   => 'test-meta-password-placeholder',
  'access_key'      => 'test-access-key-placeholder',
  'secret_key'      => 'test-secret-key-placeholder',
  'root_user'       => 'test-root-user-placeholder',
  'root_password'   => 'test-root-password-placeholder',
  'webdav_user'     => 'test-webdav-user-placeholder',
  'webdav_password' => 'test-webdav-password-placeholder',
  'passphrase'      => 'test-passphrase-placeholder'
}.freeze

module JuicefsHelpers
  def release
    @release ||= Bosh::Template::Test::ReleaseDir.new(File.join(File.dirname(__FILE__), '..'))
  end

  def juicefs_link(props = {}, addresses = ['10.0.0.1'])
    instances = addresses.each_with_index.map do |addr, i|
      Bosh::Template::Test::LinkInstance.new(id: "vol-#{i}", index: i, address: addr)
    end
    base = { 'volume_name' => 'test-volume',
             'meta_url' => 'postgres://juicefs@10.0.0.9:5432/juicefs',
             'meta_password' => SECRETS['meta_password'] }
    [Bosh::Template::Test::Link.new(name: 'juicefs', instances: instances,
                                    properties: { 'juicefs' => base.merge(props) })]
  end

  def instance_spec(address = '10.0.0.1')
    Bosh::Template::Test::InstanceSpec.new(id: 'node-0', index: 0, address: address, ip: address)
  end

  # Plain properties that stand in for the link.
  def plain(extra = {})
    { 'juicefs' => { 'volume_name' => 'test-volume',
                     'meta_url' => 'postgres://juicefs@10.0.0.9:5432/juicefs',
                     'meta_password' => SECRETS['meta_password'] }.merge(extra) }
  end

  def deep_merge(a, b)
    a.merge(b) { |_k, x, y| x.is_a?(Hash) && y.is_a?(Hash) ? deep_merge(x, y) : y }
  end

  # Every non-comment line that holds the word juicefs followed by an
  # invocation: the command lines a process would carry.
  def command_text(rendered)
    rendered.lines.reject { |l| l.strip.start_with?('#') }.join
  end
end

RSpec.configure { |c| c.include JuicefsHelpers }
