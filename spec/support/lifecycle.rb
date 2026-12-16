require 'tmpdir'
require 'fileutils'
require 'open3'

# These examples run the rendered job scripts under bash, with a fake curl,
# a fake juicefs, and a sleep that returns at once first on PATH. The fake
# curl answers each URL from a scripted list of responses. The fake juicefs
# records every call and its environment, and it fails its status command
# until the call number that the example names.
shared_context 'with lifecycle scripts' do
  let(:fake_curl) { File.expand_path('fake_curl.rb', __dir__) }

  around do |example|
    Dir.mktmpdir('juicefs-lifecycle') do |dir|
      @dir = dir
      %w[bin fake jfs pkg/bin].each { |sub| FileUtils.mkdir_p(File.join(dir, sub)) }
      FileUtils.ln_s(fake_curl, File.join(dir, 'bin', 'curl'))
      install_script(File.join(dir, 'bin', 'sleep'), "#!/bin/sh\nexit 0\n")
      install_script(File.join(dir, 'bin', 'timeout'), "#!/bin/sh\nshift\nexec \"$@\"\n")
      install_script(File.join(dir, 'pkg', 'bin', 'juicefs'), <<~'SH')
        #!/bin/sh
        printf '%s\n' "$*" >>"${FAKE_JUICEFS_DIR}/calls.log"
        printf '%s|%s|%s\n' "${META_PASSWORD-}" "${JFS_RSA_PASSPHRASE-}" "${MINIO_ROOT_PASSWORD-}" >>"${FAKE_JUICEFS_DIR}/env.log"
        case " $* " in
          *" status "*)
            n=$(cat "${FAKE_JUICEFS_DIR}/status-count" 2>/dev/null || echo 0)
            n=$((n + 1))
            echo "${n}" >"${FAKE_JUICEFS_DIR}/status-count"
            [ "${n}" -ge "$(cat "${FAKE_JUICEFS_DIR}/status-succeeds-on" 2>/dev/null || echo 1)" ] || exit 1
            ;;
        esac
        exit 0
      SH
      example.run
    end
  end

  def install_script(path, body)
    File.write(path, body)
    FileUtils.chmod(0o755, path)
  end

  def respond(map)
    File.write(File.join(@dir, 'fake', 'responses.json'), JSON.generate(map))
  end

  def volume_appears_on_status_call(n)
    File.write(File.join(@dir, 'jfs', 'status-succeeds-on'), n.to_s)
  end

  def calls
    path = File.join(@dir, 'fake', 'calls.log')
    File.exist?(path) ? File.readlines(path).map { |l| JSON.parse(l) } : []
  end

  def juicefs_calls
    path = File.join(@dir, 'jfs', 'calls.log')
    File.exist?(path) ? File.readlines(path, chomp: true) : []
  end

  def juicefs_environments
    path = File.join(@dir, 'jfs', 'env.log')
    File.exist?(path) ? File.readlines(path, chomp: true) : []
  end

  # render writes a template under the job directory in @dir, with every job
  # and package path pointing there, and returns its path.
  def render(job_name, template, properties, name, consumes: juicefs_link)
    out = release.job(job_name).template(template).render(properties, spec: instance_spec, consumes: consumes)
    out = out.gsub("/var/vcap/jobs/#{job_name}", File.join(@dir, 'job'))
             .gsub("/var/vcap/data/#{job_name}", File.join(@dir, 'data'))
             .gsub('/var/vcap/packages/juicefs', File.join(@dir, 'pkg'))
    path = File.join(@dir, 'job', name)
    FileUtils.mkdir_p(File.dirname(path))
    File.write(path, out)
    FileUtils.chmod(0o755, path)
    path
  end

  def run(path, *args)
    env = { 'PATH' => "#{File.join(@dir, 'bin')}:#{ENV['PATH']}", 'FAKE_CURL_DIR' => File.join(@dir, 'fake'),
            'FAKE_JUICEFS_DIR' => File.join(@dir, 'jfs'),
            'RUBYOPT' => nil, 'RUBYLIB' => nil, 'BUNDLE_GEMFILE' => nil, 'BUNDLE_BIN_PATH' => nil }
    Open3.capture3(env, 'bash', path, *args)
  end
end
