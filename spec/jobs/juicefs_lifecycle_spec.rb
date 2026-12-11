require 'spec_helper'
require 'tmpdir'
require 'fileutils'
require 'open3'

# These specs run the rendered post-start, s3-probe, and smoke-tests scripts
# under bash, with a fake curl first on PATH and a sleep that returns at
# once.  The fake answers each URL from a scripted list of responses.
describe 'juicefs lifecycle scripts' do
  let(:fake_curl) { File.expand_path('../support/fake_curl.rb', __dir__) }
  let(:gw) { { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => SECRETS['root_password'],
                                             'post_start' => { 'timeout_secs' => 10 } } } } }

  around do |example|
    Dir.mktmpdir('juicefs-lifecycle') do |dir|
      @dir = dir
      FileUtils.mkdir_p(File.join(dir, 'bin'))
      FileUtils.mkdir_p(File.join(dir, 'fake'))
      FileUtils.ln_s(fake_curl, File.join(dir, 'bin', 'curl'))
      File.write(File.join(dir, 'bin', 'sleep'), "#!/bin/sh\nexit 0\n")
      FileUtils.chmod(0o755, File.join(dir, 'bin', 'sleep'))
      example.run
    end
  end

  def respond(map)
    File.write(File.join(@dir, 'fake', 'responses.json'), JSON.generate(map))
  end

  def calls
    path = File.join(@dir, 'fake', 'calls.log')
    File.exist?(path) ? File.readlines(path).map { |l| JSON.parse(l) } : []
  end

  # render writes a template under the job directory in @dir, with every job
  # path pointing there, and returns its path.
  def render(job_name, template, properties, name, consumes: juicefs_link)
    out = release.job(job_name).template(template).render(properties, spec: instance_spec, consumes: consumes)
    out = out.gsub("/var/vcap/jobs/#{job_name}", File.join(@dir, 'job'))
             .gsub("/var/vcap/data/#{job_name}", File.join(@dir, 'data'))
    path = File.join(@dir, 'job', name)
    FileUtils.mkdir_p(File.dirname(path))
    File.write(path, out)
    FileUtils.chmod(0o755, path)
    path
  end

  def run(path, *args)
    env = { 'PATH' => "#{File.join(@dir, 'bin')}:#{ENV['PATH']}", 'FAKE_CURL_DIR' => File.join(@dir, 'fake'),
            'RUBYOPT' => nil, 'RUBYLIB' => nil, 'BUNDLE_GEMFILE' => nil, 'BUNDLE_BIN_PATH' => nil }
    Open3.capture3(env, 'bash', path, *args)
  end

  def render_gateway_scripts(props = gw)
    render('juicefs-gateway', 'config/env.sh', props, 'config/env.sh')
    render('juicefs-gateway', 'bin/s3-probe', props, 'bin/s3-probe')
    render('juicefs-gateway', 'bin/post-start', props, 'bin/post-start')
  end

  describe 'juicefs-gateway bin/s3-probe' do
    it 'passes when ListBuckets answers 200 and signs the request' do
      respond('*/' => [[200, '<ListAllMyBucketsResult/>']])
      path = render_gateway_scripts.then { File.join(@dir, 'job', 'bin', 's3-probe') }
      out, err, status = run(path)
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

  describe 'juicefs-gateway bin/post-start' do
    it 'waits for ready and then for an authenticated request' do
      respond('*/minio/health/ready' => [[503, ''], [200, '']], '*/' => [[200, '']])
      render_gateway_scripts
      out, err, status = run(File.join(@dir, 'job', 'bin', 'post-start'))
      expect(status.exitstatus).to eq(0), err
      expect(out).to include('reports ready', 'serves authenticated S3 requests')
    end

    it 'fails the start when the gateway never reports ready' do
      respond('*/minio/health/ready' => [[0, '']])
      render_gateway_scripts
      stub = File.join(@dir, 'bin', 'sleep')
      File.write(stub, "#!/bin/sh\nexit 0\n")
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

  describe 'juicefs-webdav bin/post-start' do
    let(:dav) { { 'juicefs' => { 'webdav' => { 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] } } } }

    it 'treats a 401 as a server that is up' do
      respond('*/' => [[0, ''], [401, '']])
      path = render('juicefs-webdav', 'bin/post-start', dav, 'bin/post-start')
      out, err, status = run(path)
      expect(status.exitstatus).to eq(0), err
      expect(out).to include('answered 401')
    end
  end

  describe 'smoke-tests bin/run' do
    let(:props) do
      { 'smoke_tests' => { 'gateway' => { 'access_key' => SECRETS['root_user'], 'secret_key' => SECRETS['root_password'] } } }
    end

    def smoke
      render('smoke-tests', 'config/env.sh', props, 'config/env.sh')
      render('smoke-tests', 'bin/run', props, 'bin/run')
    end

    it 'fails when a gateway is not ready' do
      respond('*/minio/health/ready' => [[503, '']])
      out, _err, status = run(smoke)
      expect(status.exitstatus).to eq(1)
      expect(out).to include('answered 503')
    end

    it 'sends no secret on any curl command line' do
      respond('*/minio/health/ready' => [[200, '']], '*' => [[200, '']])
      run(smoke)
      expect(calls).not_to be_empty
      calls.each do |args|
        SECRETS.each_value { |v| expect(args.join(' ')).not_to include(v) }
      end
    end

    it 'fails when the stored object does not come back' do
      respond('*/minio/health/ready' => [[200, '']])
      path = smoke
      respond('*/minio/health/ready' => [[200, '']], '*' => [[200, 'something else']])
      out, _err, status = run(path)
      expect(status.exitstatus).to eq(1)
      expect(out).to include('FAIL')
    end
  end
end
