require 'spec_helper'
require 'support/link_consumer_examples'
require 'support/lifecycle'

describe 'juicefs-gateway' do
  let(:gw) { { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => SECRETS['root_password'] } } } }

  it 'consumes the juicefs_mount link under the name the volume driver uses' do
    consumes = YAML.load_file(File.join(__dir__, '../../jobs/juicefs-gateway/spec')).fetch('consumes')
    expect(consumes).to eq([{ 'name' => 'juicefs_volume', 'type' => 'juicefs_mount', 'optional' => true }])
  end

  describe 'bin/run' do
    include_examples 'a link consumer', 'juicefs-gateway', 'bin/run',
                     { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => SECRETS['root_password'] } } }

    let(:template) { release.job('juicefs-gateway').template('bin/run') }

    it 'passes the flags that every process needs and leaves the background jobs to the mount' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--no-agent', '--no-usage-report', '--metrics \'127.0.0.1:9567\'', '--cache-dir')
      expect(out).to include("'0.0.0.0:9000'")
      expect(out).to include('--no-bgjob')
      expect(out).not_to include('--backup-meta')
    end

    it 'takes the background jobs and the metadata backups when it is told to own them' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'background_jobs' => true } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--backup-meta 3600s')
      expect(out).not_to include('--no-bgjob')
    end

    it 'brackets IPv6 listen addresses' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'bind_address' => '::' } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include("'[::]:9000'")
    end

    it 'waits for the volume before it execs the server' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('VOLUME_WAIT_SECS=180')
      expect(out.index('wait_for_volume')).to be < out.index('exec /var/vcap/packages/juicefs/bin/juicefs')
    end

    it 'refuses a negative volume wait' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'volume_wait_secs' => -1 } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/volume_wait_secs/)
    end

    it 'refuses half of a TLS key pair' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'certificate' => FAKE_CERT } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.gateway.tls.key is not/)
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'key' => FAKE_KEY } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.gateway.tls.certificate is not/)
    end
  end

  describe 'config/env.sh' do
    let(:template) { release.job('juicefs-gateway').template('config/env.sh') }

    it 'exports every secret under its upstream variable name' do
      link = juicefs_link('juicefs' => { 'encryption' => { 'passphrase' => SECRETS['passphrase'] } })
      out = template.render(gw, consumes: link, spec: instance_spec)
      expect(out).to include("export META_PASSWORD='#{SECRETS['meta_password']}'")
      expect(out).to include("export MINIO_ROOT_USER='#{SECRETS['root_user']}'")
      expect(out).to include("export MINIO_ROOT_PASSWORD='#{SECRETS['root_password']}'")
      expect(out).to include("export JFS_RSA_PASSPHRASE='#{SECRETS['passphrase']}'")
    end

    it 'leaves the object store keys out, because a client reads them from the metadata engine' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).not_to include(SECRETS['access_key'])
      expect(out).not_to include(SECRETS['secret_key'])
      expect(out).not_to include('JFS_RSA_PASSPHRASE')
    end

    it 'points SSL_CERT_FILE at the bundle when the object store has a CA' do
      expect(template.render(gw, consumes: juicefs_link, spec: instance_spec))
        .to include('export SSL_CERT_FILE=/var/vcap/data/juicefs-gateway/ca-bundle.crt')
      no_ca = juicefs_link('juicefs' => { 'storage' => { 'ca_cert' => '' } })
      expect(template.render(gw, consumes: no_ca, spec: instance_spec)).not_to include('SSL_CERT_FILE')
    end

    it 'refuses a short root user and a short root password' do
      short = { 'juicefs' => { 'gateway' => { 'root_user' => 'ab', 'root_password' => SECRETS['root_password'] } } }
      expect { template.render(short, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/root_user/)
      short = { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => 'short' } } }
      expect { template.render(short, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/root_password/)
    end

    it 'falls back to plain properties for the metadata password and the passphrase' do
      props = deep_merge(gw, plain('juicefs' => { 'metadata' => { 'password' => 'test-plain-meta-password-placeholder' },
                                                  'encryption' => { 'passphrase' => 'test-plain-passphrase-placeholder' } }))
      out = template.render(props, spec: instance_spec)
      expect(out).to include("export META_PASSWORD='test-plain-meta-password-placeholder'")
      expect(out).to include("export JFS_RSA_PASSPHRASE='test-plain-passphrase-placeholder'")
    end

    it 'refuses an empty metadata password' do
      link = juicefs_link('juicefs' => { 'metadata' => { 'password' => '' } })
      expect { template.render(gw, consumes: link, spec: instance_spec) }.to raise_error(/juicefs.metadata.password is empty/)
    end

    it 'quotes a secret that holds a single quote' do
      link = juicefs_link('juicefs' => { 'metadata' => { 'password' => "it's" } })
      expect(template.render(gw, consumes: link, spec: instance_spec)).to include(%q(export META_PASSWORD='it'\''s'))
    end
  end

  describe 'tls/store-ca.crt' do
    let(:template) { release.job('juicefs-gateway').template('tls/store-ca.crt') }

    it 'renders the object store CA from the link, or from its own property without one' do
      expect(template.render(gw, consumes: juicefs_link, spec: instance_spec)).to eq(FAKE_CA)
      other = "-----BEGIN CERTIFICATE-----\nMIIBother\n-----END CERTIFICATE-----\n"
      props = deep_merge(gw, plain('juicefs' => { 'storage' => { 'ca_cert' => other } }))
      expect(template.render(props, spec: instance_spec)).to eq(other)
    end
  end

  describe 'config/bpm.yml' do
    let(:template) { release.job('juicefs-gateway').template('config/bpm.yml') }

    it 'carries no secret and runs the wrapper' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      SECRETS.each_value { |v| expect(out).not_to include(v) }
      process = YAML.safe_load(out)['processes'][0]
      expect(process['executable']).to eq('/var/vcap/jobs/juicefs-gateway/bin/run')
      expect(process['ephemeral_disk']).to eq(true)
    end

    it 'refuses half of a TLS key pair' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'key' => FAKE_KEY } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.gateway.tls.certificate is not/)
    end
  end

  describe 'bin/pre-start' do
    let(:template) { release.job('juicefs-gateway').template('bin/pre-start') }

    it 'installs the pair where the embedded MinIO code looks for it' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('public.crt', 'private.key', '.minio/certs')
    end

    it 'installs nothing for plain HTTP' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).not_to include('install -o vcap -g vcap -m 0644 "${JOB_DIR}/tls/certificate.pem"')
    end

    it 'builds the CA bundle from the stemcell roots and the object store CA' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('/etc/ssl/certs/ca-certificates.crt', 'tls/store-ca.crt', 'ca-bundle.crt')
      no_ca = juicefs_link('juicefs' => { 'storage' => { 'ca_cert' => '' } })
      expect(template.render(gw, consumes: no_ca, spec: instance_spec)).not_to include('ca-bundle.crt')
    end
  end

  describe 'tls/key.pem' do
    let(:template) { release.job('juicefs-gateway').template('tls/key.pem') }

    it 'ends with exactly one newline, because the embedded MinIO code refuses a key with trailing data' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      expect(template.render(props, consumes: juicefs_link, spec: instance_spec)).to eq(FAKE_KEY)
    end
  end

  describe 'lifecycle scripts' do
    include_context 'with lifecycle scripts'

    let(:gw_short) { deep_merge(gw, 'juicefs' => { 'gateway' => { 'post_start' => { 'timeout_secs' => 10 } } }) }

    def render_gateway_scripts(props = gw_short, consumes: juicefs_link)
      %w[config/env.sh bin/s3-probe bin/post-start bin/run].each do |name|
        render('juicefs-gateway', name, props, name, consumes: consumes)
      end
    end

    describe 'bin/run' do
      it 'starts the server at once when the volume exists' do
        render_gateway_scripts
        _out, err, status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(status.exitstatus).to eq(0), err
        expect(juicefs_calls.length).to eq(2)
        expect(juicefs_calls.first).to start_with('--no-agent status ')
        expect(juicefs_calls.last).to start_with('--no-agent gateway ')
      end

      it 'waits until the volume is formatted and then starts the server' do
        volume_appears_on_status_call(3)
        render_gateway_scripts
        _out, err, status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(status.exitstatus).to eq(0), err
        expect(juicefs_calls.map { |c| c.split.take(2).last }).to eq(%w[status status status gateway])
      end

      it 'checks the volume with the metadata URL the server uses' do
        render_gateway_scripts
        run(File.join(@dir, 'job', 'bin', 'run'))
        url = "postgres://juicefs:@10.0.0.9:5432/juicefs?sslmode=disable"
        expect(juicefs_calls.first).to eq("--no-agent status #{url}")
        expect(juicefs_calls.last).to include(url)
      end

      it 'fails without starting the server when the volume never appears' do
        volume_appears_on_status_call(1_000)
        props = deep_merge(gw_short, 'juicefs' => { 'gateway' => { 'volume_wait_secs' => 0 } })
        render_gateway_scripts(props)
        _out, err, status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(status.exitstatus).to eq(1)
        expect(err).to include('test-volume', 'did not appear within 0 seconds')
        expect(juicefs_calls.map { |c| c.split.take(2).last }).to eq(%w[status])
      end

      it 'hands the secrets to the server through the environment and prints none' do
        link = juicefs_link('juicefs' => { 'encryption' => { 'passphrase' => SECRETS['passphrase'] } })
        volume_appears_on_status_call(2)
        render_gateway_scripts(consumes: link)
        out, err, _status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(juicefs_environments.last).to eq([SECRETS['meta_password'], SECRETS['passphrase'], SECRETS['root_password']].join('|'))
        juicefs_calls.each { |c| SECRETS.each_value { |v| expect(c).not_to include(v) } }
        SECRETS.each_value { |v| expect(out + err).not_to include(v) }
      end
    end

    describe 'bin/s3-probe' do
      it 'passes when ListBuckets answers 200 and signs the request' do
        respond('*/' => [[200, '<ListAllMyBucketsResult/>']])
        render_gateway_scripts
        out, err, status = run(File.join(@dir, 'job', 'bin', 's3-probe'))
        expect(status.exitstatus).to eq(0), err
        expect(out).to include('answered 200')
        args = calls.first.join(' ')
        expect(args).to include('-K -')
        expect(args).not_to include(SECRETS['root_user'])
        expect(args).not_to include(SECRETS['root_password'])
      end

      it 'exits 2 when the credentials are refused' do
        respond('*/' => [[403, '<Error/>']])
        render_gateway_scripts
        _out, _err, status = run(File.join(@dir, 'job', 'bin', 's3-probe'))
        expect(status.exitstatus).to eq(2)
      end

      it 'exits 1 when the gateway is not up' do
        respond('*/' => [[0, '']])
        render_gateway_scripts
        _out, _err, status = run(File.join(@dir, 'job', 'bin', 's3-probe'))
        expect(status.exitstatus).to eq(1)
      end

      it 'dials the loopback address for a wildcard bind' do
        respond('*/' => [[200, '']])
        render_gateway_scripts
        run(File.join(@dir, 'job', 'bin', 's3-probe'))
        expect(calls.first.last).to eq('http://127.0.0.1:9000/')
      end
    end

    describe 'bin/post-start' do
      it 'waits for ready and then for an authenticated request' do
        respond('*/minio/health/ready' => [[503, ''], [200, '']], '*/' => [[200, '']])
        render_gateway_scripts
        out, err, status = run(File.join(@dir, 'job', 'bin', 'post-start'))
        expect(status.exitstatus).to eq(0), err
        expect(out).to include('reports ready', 'serves authenticated S3 requests')
      end

      it 'fails the start when the gateway never reports ready' do
        respond('*/minio/health/ready' => [[0, '']])
        props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'post_start' => { 'timeout_secs' => 0 } } })
        render_gateway_scripts(props)
        _out, _err, status = run(File.join(@dir, 'job', 'bin', 'post-start'))
        expect(status.exitstatus).to eq(1)
      end

      it 'fails at once when the credentials are refused' do
        respond('*/minio/health/ready' => [[200, '']], '*/' => [[403, '']])
        render_gateway_scripts
        _out, _err, status = run(File.join(@dir, 'job', 'bin', 'post-start'))
        expect(status.exitstatus).to eq(1)
      end
    end
  end
end
