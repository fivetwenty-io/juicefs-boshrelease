require 'spec_helper'

describe 'smoke-tests' do
  let(:job) { release.job('smoke-tests') }
  let(:run) { job.template('bin/run') }
  let(:env) { job.template('config/env.sh') }
  let(:base) { { 'smoke_tests' => { 'gateway' => { 'access_key' => SECRETS['root_user'], 'secret_key' => SECRETS['root_password'] } } } }

  it 'takes the gateway address and the bucket from the link' do
    out = run.render(base, consumes: juicefs_link)
    expect(out).to include("'10.0.0.1'")
    expect(out).to include("local bucket='test-volume'")
    expect(out).to include('check_gateway')
    expect(out).not_to include('check_webdav')
    expect(out).not_to include('check_mount')
  end

  it 'prefers explicit addresses over the link' do
    props = deep_merge(base, 'smoke_tests' => { 'gateway' => { 'addresses' => ['10.0.0.50', 'fd00::1'] } })
    out = run.render(props, consumes: juicefs_link)
    expect(out).to include("'10.0.0.50' '[fd00::1]'")
  end

  it 'works without a link when addresses and the bucket are set' do
    props = deep_merge(base, 'smoke_tests' => { 'gateway' => { 'addresses' => ['10.0.0.50'], 'bucket' => 'other-volume' } })
    expect(run.render(props)).to include("local bucket='other-volume'")
  end

  it 'refuses to render with no link, addresses, or bucket' do
    expect { run.render(base) }.to raise_error(/smoke_tests.gateway.addresses is empty/)
    props = deep_merge(base, 'smoke_tests' => { 'gateway' => { 'addresses' => ['10.0.0.50'] } })
    expect { run.render(props) }.to raise_error(/bucket is empty/)
  end

  it 'refuses a gateway check without credentials' do
    expect { env.render({}, consumes: juicefs_link) }.to raise_error(/access_key/)
  end

  it 'adds the WebDAV and mount checks when they are on' do
    props = deep_merge(base, 'smoke_tests' => { 'webdav' => { 'enabled' => true, 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] },
                                                'mount' => { 'path' => '/var/vcap/data/juicefs-mount/mnt' } })
    out = run.render(props, consumes: juicefs_link)
    expect(out).to include('check_webdav', 'check_mount')
  end

  it 'refuses a run that checks nothing' do
    props = { 'smoke_tests' => { 'gateway' => { 'enabled' => false } } }
    expect { run.render(props, consumes: juicefs_link) }.to raise_error(/every smoke test is off/)
  end

  it 'verifies TLS against the CA, or warns and skips verification' do
    tls = deep_merge(base, 'smoke_tests' => { 'gateway' => { 'tls' => { 'enabled' => true, 'ca' => FAKE_CA } } })
    expect(run.render(tls, consumes: juicefs_link)).to include('--cacert "${JOB_DIR}/tls/gateway-ca.crt"')
    tls = deep_merge(base, 'smoke_tests' => { 'gateway' => { 'tls' => { 'enabled' => true } } })
    out = run.render(tls, consumes: juicefs_link)
    expect(out).to include('CURL_TLS=(-k)', 'WARNING')
  end

  it 'keeps every secret out of the script and in the environment file' do
    props = deep_merge(base, 'smoke_tests' => { 'webdav' => { 'enabled' => true, 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] } })
    out = run.render(props, consumes: juicefs_link)
    SECRETS.each_value { |v| expect(out).not_to include(v) }
    e = env.render(props, consumes: juicefs_link)
    expect(e).to include("export MINIO_ROOT_USER='#{SECRETS['root_user']}'", "export WEBDAV_PASSWORD='#{SECRETS['webdav_password']}'")
  end
end
