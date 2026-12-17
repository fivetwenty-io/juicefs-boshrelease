require 'erb'
require 'json'
require 'yaml'
require 'open3'
require 'tmpdir'
require 'fileutils'
require 'ostruct'
require 'shellwords'
require 'minitest/autorun'

ROOT = File.expand_path('..', __dir__)

class RenderContext
  attr_reader :spec

  def initialize(job, properties = {}, links = {}, bootstrap = true)
    job_spec = YAML.load_file(File.join(ROOT, 'jobs', job, 'spec'))
    defaults = job_spec.fetch('properties', {}).transform_values { |value| value['default'] }
    # BOSH treats a nil property as unset and uses the spec default.
    @properties = defaults.merge(properties) { |_name, default, value| value.nil? ? default : value }
    @links = links
    @spec = OpenStruct.new(id: 'local-vm', bootstrap: bootstrap)
  end

  # Like BOSH, a default given here applies when the property is unset.
  def p(name, *default)
    value = @properties.fetch(name)
    value.nil? && !default.empty? ? default.first : value
  end

  def link(name)
    @links.fetch(name)
  end

  def if_link(name)
    yield @links[name] if @links.key?(name)
  end

  def render(job, template)
    ERB.new(File.read(File.join(ROOT, 'jobs', job, 'templates', template))).result(binding)
  end

  # BOSH renders the monit file with the same ERB context as job templates.
  def render_monit(job)
    ERB.new(File.read(File.join(ROOT, 'jobs', job, 'monit'))).result(binding)
  end
end

class CloudControllerLinkTemplatesTest < Minitest::Test
  def test_registration_uses_public_api_route_and_preserves_tls_ca_json_escaping
    properties = {
      'juicefs.cf.password' => "secret\"with\nnewlines",
      'juicefs.cf.system_domain' => 'system.example.com',
      'juicefs.cf.additional_ca_certificates' => ['router-root'],
      'juicefs.acceptance.apps_domain' => 'apps.example.com'
    }
    broker = FakeLink.new({'juicefs.broker.port' => 8080, 'juicefs.broker.username' => 'broker', 'juicefs.broker.password' => 'secret'})
    links = {'juicefs_broker' => broker}

    %w[register-broker deregister-broker].each do |job|
      config = JSON.parse(RenderContext.new(job, properties, links).render(job, 'config.json.erb'))
      assert_equal 'https://api.system.example.com', config['apiURL']
      assert_equal 'router-root', config['caCert']
      assert_equal properties['juicefs.cf.password'], config['cfPassword']
    end

    links.delete('juicefs_broker')
    acceptance = JSON.parse(RenderContext.new('juicefs-acceptance-tests', properties, links).render('juicefs-acceptance-tests', 'config.json.erb'))
    assert_equal 'https://api.system.example.com', acceptance['apiURL']
    assert_equal 'router-root', acceptance['caCert']
    assert_equal properties['juicefs.acceptance.apps_domain'], acceptance['appsDomain']
  end
end

class FakeLink
  attr_reader :instances

  def initialize(properties, id = 'local-vm')
    @properties = properties
    @instances = [OpenStruct.new(id: id)]
  end

  # Like BOSH, a default given here applies when the provider does not
  # share the property.
  def p(name, *default)
    return default.first if !@properties.key?(name) && !default.empty?
    @properties.fetch(name)
  end
end

class VolumeLifecycleTemplatesTest < Minitest::Test
  def render(template, properties = {})
    RenderContext.new('juicefs-volume', properties).render('juicefs-volume', template)
  end

  def assert_valid_bash(script)
    IO.popen(['bash', '-n'], 'r+', err: [:child, :out]) do |io|
      io.write(script)
      io.close_write
      assert_equal '', io.read
    end
    assert $?.success?, 'rendered script is not valid bash'
  end

  def test_stop_waits_for_the_client_before_detaching_and_killing_it
    ctl = render('ctl.erb')
    assert_valid_bash(ctl)
    assert_includes ctl, 'STOP_TIMEOUT=120'
    assert_includes ctl, "MOUNT_POINT='/var/vcap/data/juicefs-volume/mount'"
    assert_includes ctl[ctl.index('  stop)')..], 'stop_recorded'
    assert_includes ctl[ctl.index('stop_recorded() {')..], 'stop_clients "$pid" "${start:-}" "${boot:-}"'
    stop = ctl[ctl.index('stop_clients() {')..ctl.index('case "${1:-}" in')]
    term = stop.index('kill -TERM')
    wait = stop.index('STOP_TIMEOUT', term)
    detach = stop.index('umount -l', wait)
    kill = stop.index('kill -KILL', detach)
    assert term && wait && detach && kill, 'stop must TERM, wait, detach the mount, then KILL'
  end

  # The launcher leads a process group whose id is the recorded PID, and the
  # FUSE server of JuiceFS stays in it after its supervisor is gone.
  def test_stop_reaches_every_juicefs_process_of_the_client_group
    ctl = render('ctl.erb')
    assert_includes ctl, 'pgrep -g "$leader"'
    assert_includes ctl, '[ "$pgid" = "$leader" ] && [ "$comm" = juicefs ] || continue'
    assert_includes ctl, 'if [ -z "$recorded" ] || [ "$start" -ge "$recorded" ]; then'
    stop = ctl[ctl.index('stop_clients() {')..ctl.index('case "${1:-}" in')]
    assert_includes stop, 'kill -KILL -- "-$pid"'
    assert_includes ctl, "running() {\n  ours \"$@\" || [ -n \"$(group_clients \"$@\")\" ]"
  end

  # JuiceFS rewrites its process title, so the ctl finds its client through
  # the record and never through the command line.
  def test_ctl_identifies_its_client_by_record_and_not_by_command_line
    ctl = render('ctl.erb')
    refute_includes ctl, '/cmdline'
    assert_includes ctl, '[ "$3" = "$BOOT_ID" ] && [ "$start" = "$2" ]'
  end

  def test_start_stops_juicefs_processes_that_outlived_the_previous_client
    ctl = render('ctl.erb')
    start = ctl[ctl.index('  start)')..ctl.index('  stop)')]
    previous = start.index('write_record "$PREVIOUS_RECORD" "$previous"')
    record = start.index('write_record "$RECORD" "$$ ')
    pidfile = start.index('echo $$ > "$PIDFILE"')
    stragglers = start.index('stop_recorded "$previous"')
    clear = start.index('clear_stale_mount')
    assert previous && record && pidfile && stragglers && clear &&
           previous < record && record < pidfile && pidfile < stragglers && stragglers < clear,
           'start must record the previous clients, record itself, write its pidfile, stop the previous clients, and then clear the stale mount'
    stop = ctl[ctl.index('  stop)')..]
    assert_includes stop, 'stop_recorded "$(recorded)"'
    assert_includes stop, 'rm -f "$PIDFILE" "$RECORD" "$PREVIOUS_RECORD"'
  end

  def test_start_clears_a_stale_mount_before_creating_the_mount_point
    ctl = render('ctl.erb')
    assert_valid_bash(ctl)
    start = ctl[ctl.index('  start)')..]
    clear = start.index('clear_stale_mount')
    create = start.index('install -d -m 0755 "$MOUNT_POINT"')
    assert clear && create && clear < create, 'start must clear a stale mount before creating the mount point'
    assert_includes ctl, 'umount -l "$MOUNT_POINT"'
    pre_start = render('pre-start.erb')
    assert_valid_bash(pre_start)
    refute_includes pre_start, '/var/vcap/data/juicefs-volume/mount', 'pre-start runs before stale mount cleanup'
  end

  def test_monit_stop_timeout_covers_the_ctl_stop_timeout
    assert_includes RenderContext.new('juicefs-volume').render_monit('juicefs-volume'),
      'stop program "/var/vcap/jobs/juicefs-volume/bin/ctl stop" with timeout 135 seconds'
    custom = {'juicefs.volume.stop_timeout' => 200}
    assert_includes render('ctl.erb', custom), 'STOP_TIMEOUT=200'
    assert_includes RenderContext.new('juicefs-volume', custom).render_monit('juicefs-volume'), 'with timeout 215 seconds'
  end

  def test_stop_timeout_must_outlast_the_client_grace_period_and_fit_the_agent_stop_window
    [30, 59, 241, '120'].each do |value|
      assert_raises(RuntimeError) { render('ctl.erb', 'juicefs.volume.stop_timeout' => value) }
    end
    assert_includes render('ctl.erb', 'juicefs.volume.stop_timeout' => 240), 'STOP_TIMEOUT=240'
    assert_includes render('ctl.erb', 'juicefs.volume.stop_timeout' => 60), 'STOP_TIMEOUT=60'
    # BOSH treats a nil property as unset, so it takes the spec default.
    assert_includes render('ctl.erb', 'juicefs.volume.stop_timeout' => nil), 'STOP_TIMEOUT=120'
  end

  def test_mount_point_is_shell_quoted
    ctl = render('ctl.erb', 'juicefs.volume.mount_point' => "/var/vcap/data/it's here")
    assert_valid_bash(ctl)
    assert_includes ctl, %q(MOUNT_POINT='/var/vcap/data/it'\''s here')
  end

  # The stop specs run the rendered ctl against real processes, with the job's
  # run, log, job, and cache directories moved into a temporary directory and
  # /dev/null standing in for /dev/fuse. They need /proc, so they run only on
  # Linux.
  def with_sandboxed_ctl
    skip 'needs /proc' unless File.exist?('/proc/self/cmdline')
    Dir.mktmpdir do |dir|
      mount_point = File.join(dir, 'mount')
      ctl = render('ctl.erb', 'juicefs.volume.mount_point' => mount_point)
        .gsub('/var/vcap/sys/run/juicefs-volume', File.join(dir, 'run'))
        .gsub('/var/vcap/sys/log/juicefs-volume', File.join(dir, 'log'))
        .gsub('/var/vcap/jobs/juicefs-volume', File.join(dir, 'job'))
        .gsub('/var/vcap/data/juicefs-volume/cache', File.join(dir, 'cache'))
        .gsub('/dev/fuse', '/dev/null')
      %w[run log job/bin bin].each { |sub| FileUtils.mkdir_p(File.join(dir, sub)) }
      File.write(File.join(dir, 'ctl'), ctl)
      # A link named juicefs gives a stand-in shell the command name of a
      # JuiceFS client.
      File.symlink('/bin/sh', File.join(dir, 'bin', 'juicefs'))
      spawned = []
      spawn = lambda do |*command|
        pid = Process.spawn(*command, pgroup: true, out: File::NULL, err: File::NULL)
        spawned << [pid, Process.detach(pid)]
        sleep 0.2
        pid
      end
      run = lambda do |command|
        began = Process.clock_gettime(Process::CLOCK_MONOTONIC)
        _, status = Open3.capture2e('timeout', '30', 'bash', File.join(dir, 'ctl'), command)
        assert status.success?, "ctl #{command} failed or did not finish"
        Process.clock_gettime(Process::CLOCK_MONOTONIC) - began
      end
      # stop writes the records that ctl start would have written, and runs
      # ctl stop.
      stop = lambda do |record, previous = nil|
        File.write(File.join(dir, 'run', 'juicefs-volume.pid'), "#{record.split.first}\n")
        File.write(File.join(dir, 'run', 'juicefs-volume.record'), "#{record}\n")
        File.write(File.join(dir, 'run', 'juicefs-volume.previous.record'), "#{previous}\n") if previous
        run.call('stop')
      end
      begin
        yield dir, mount_point, spawn, stop, run
      ensure
        spawned.each do |pid, waiter|
          Process.kill('KILL', -pid) rescue nil
          waiter.join
        end
      end
    end
  end

  def alive?(pid)
    File.exist?("/proc/#{pid}/cmdline") && !File.read("/proc/#{pid}/cmdline").empty?
  end

  # record is the line that ctl start writes for a process: its PID, its start
  # time, and the boot id. An offset makes it name an earlier process that
  # had the same PID.
  def record(pid, offset = 0)
    start = File.read("/proc/#{pid}/stat").split(') ').last.split[19].to_i + offset
    "#{pid} #{start} #{File.read('/proc/sys/kernel/random/boot_id').strip}"
  end

  def wait_for(path)
    50.times do
      return if File.exist?(path)
      sleep 0.1
    end
    flunk "#{path} never appeared"
  end

  # install_client makes the job's mount script run a stand-in client. Like
  # JuiceFS 1.4.2, which rewrites its process title, the stand-in does not end
  # its command line with the mount point, which the title cuts off.
  def install_client(dir, mount_point, script)
    mount = File.join(dir, 'job', 'bin', 'mount')
    File.write(mount, "#!/bin/bash\nexec #{File.join(dir, 'bin', 'juicefs')} -c #{Shellwords.escape(script)} juicefs --no-agent mount --foreground #{Shellwords.escape(mount_point[0..-5])}\n")
    File.chmod(0755, mount)
  end

  def flusher(marker)
    "trap 'sleep 0.5; echo flushed > #{marker}; exit 0' TERM; : > #{marker}.ready; while :; do sleep 0.1; done"
  end

  def test_stop_sends_term_to_a_client_whose_title_hides_its_mount_point_and_waits_for_its_flush
    with_sandboxed_ctl do |dir, mount_point, spawn, _stop, run|
      marker = File.join(dir, 'flushed')
      install_client(dir, mount_point, flusher(marker))
      client = spawn.call('bash', File.join(dir, 'ctl'), 'start')
      wait_for("#{marker}.ready")
      refute_includes File.read("/proc/#{client}/cmdline").split("\0"), mount_point
      took = run.call('stop')
      assert File.exist?(marker), 'stop did not send the client TERM, or did not wait for its flush'
      refute alive?(client), 'stop left the JuiceFS client running'
      assert_operator took, :>=, 0.5
      refute File.exist?(File.join(dir, 'run', 'juicefs-volume.record')), 'stop left the record behind'
    end
  end

  def test_start_stops_the_fuse_server_that_a_dead_client_left_before_it_starts_another
    with_sandboxed_ctl do |dir, mount_point, spawn, _stop, _run|
      marker = File.join(dir, 'flushed')
      server_pid = File.join(dir, 'server.pid')
      juicefs = File.join(dir, 'bin', 'juicefs')
      install_client(dir, mount_point, "#{juicefs} -c #{Shellwords.escape(flusher(marker))} juicefs mount & echo $! > #{server_pid}; wait")
      client = spawn.call('bash', File.join(dir, 'ctl'), 'start')
      wait_for("#{marker}.ready")
      server = File.read(server_pid).to_i
      Process.kill('KILL', client)
      started = File.join(dir, 'started')
      install_client(dir, mount_point, "if kill -0 #{server} 2>/dev/null; then echo shared > #{started}; else echo alone > #{started}; fi; while :; do sleep 0.1; done")
      spawn.call('bash', File.join(dir, 'ctl'), 'start')
      wait_for(started)
      assert File.exist?(marker), 'start did not send the FUSE server TERM, or did not wait for its flush'
      assert_equal "alone\n", File.read(started), 'a second client started beside the FUSE server of the first'
    end
  end

  def test_stop_never_signals_a_process_that_took_a_stale_pid
    with_sandboxed_ctl do |dir, _mount_point, spawn, stop, _run|
      unrelated = spawn.call('sleep', '300')
      other_client = spawn.call(File.join(dir, 'bin', 'juicefs'), '-c', 'sleep 300 & while :; do sleep 0.1; done', 'juicefs', 'mount')
      took = stop.call(record(unrelated, -1), record(other_client, -1))
      assert alive?(unrelated), 'stop signaled an unrelated process whose pid was in the record'
      assert alive?(other_client), 'stop signaled a JuiceFS process that took the pid of a recorded client'
      assert_operator took, :<, 10, 'stop waited on processes that are not the job\'s'
    end
  end

  def test_stop_still_stops_the_job_processes_named_in_its_records
    with_sandboxed_ctl do |dir, _mount_point, spawn, stop, _run|
      mount = File.join(dir, 'job', 'bin', 'mount')
      File.write(mount, "trap 'exit 0' TERM\nwhile :; do sleep 0.1; done\n")
      script = spawn.call('bash', mount)
      client = spawn.call(File.join(dir, 'bin', 'juicefs'), '-c', "trap 'exit 0' TERM; while :; do sleep 0.1; done", 'juicefs', 'mount')
      took = stop.call(record(client), record(script))
      refute alive?(client), 'stop left the JuiceFS client running'
      refute alive?(script), 'stop left the job\'s mount script running'
      assert_operator took, :<, 10
    end
  end
end

class AzureTemplatesTest < Minitest::Test
  def setup
    @metadata = {'type' => 'postgres', 'host' => 'server.postgres.database.azure.com', 'database' => 'juicefs', 'user' => 'identity', 'password' => ''}
    @storage = {'type' => 'wasb', 'bucket' => 'https://container.blob.core.windows.net', 'access_key' => 'account', 'managed_identity' => true, 'managed_identity_client_id' => 'blob-client-id'}
    @proxy = FakeLink.new({'azure_postgres_auth_proxy.port' => 15432})
    @volume = FakeLink.new({'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage, 'juicefs.volume.name' => 'volume'})
  end

  def test_mounter_and_driver_use_local_proxy_and_preserve_blob_identity
    ['juicefs-volume', 'juicefs-volume-driver'].each do |job|
      props = job == 'juicefs-volume' ? {'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage} : {}
      links = {'azure_postgres_proxy' => @proxy}
      links['juicefs_volume'] = @volume if job == 'juicefs-volume-driver'
      rendered = RenderContext.new(job, props, links).render(job, 'config.json.erb')
      cfg = JSON.parse(rendered)
      assert_equal '127.0.0.1', cfg['metadata']['host']
      assert_equal 15432, cfg['metadata']['port']
      assert_equal 'sslmode=disable', cfg['metadata']['options']
      assert_equal 'identity', cfg['metadata']['user']
      assert_equal true, cfg['storage']['managed_identity']
      assert_equal 'blob-client-id', cfg['storage']['managed_identity_client_id']
    end
    assert_equal 'server.postgres.database.azure.com', @metadata['host']
  end

  def test_proxy_link_requires_colocation_and_passwordless_postgres
    props = {'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage}
    remote = FakeLink.new({'azure_postgres_auth_proxy.port' => 5432}, 'remote-vm')
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => remote}).render('juicefs-volume', 'config.json.erb') }
    @metadata['password'] = 'secret'
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => @proxy}).render('juicefs-volume', 'config.json.erb') }
    @metadata['password'] = ''
    @metadata['type'] = 'mysql'
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => @proxy}).render('juicefs-volume', 'config.json.erb') }
  end

  def test_existing_backends_without_proxy_are_preserved
    cfg = JSON.parse(RenderContext.new('juicefs-volume-driver', {}, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb'))
    assert_equal @metadata, cfg['metadata']
  end

  def test_driver_squashes_to_the_broker_directory_owner_by_default
    render = ->(props) { JSON.parse(RenderContext.new('juicefs-volume-driver', props, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb'))['volume'] }
    assert_equal '2000:2000', render.call({})['allSquash']
    assert_equal '3000:3001', render.call({'juicefs.driver.all_squash' => '3000:3001'})['allSquash']
    assert_equal '', render.call({'juicefs.driver.all_squash' => ''})['allSquash']
    assert_equal '2147483647:1', render.call({'juicefs.driver.all_squash' => '2147483647:1'})['allSquash']
  end

  def test_driver_rejects_an_all_squash_account_the_metadata_engine_cannot_store
    ['2000', '2000:', ':2000', 'a:b', '-1:2000', '2000:2000:1', '4294967294:4294967294', '2147483648:2000', '2000:2147483648', '0:2000', '2000:0', 2000, true].each do |value|
      assert_raises(RuntimeError, "all_squash #{value.inspect}") do
        RenderContext.new('juicefs-volume-driver', {'juicefs.driver.all_squash' => value}, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb')
      end
    end
  end

  def test_proxy_bpm_locks_listener_credentials_and_verified_tls
    props = {'azure_postgres_auth_proxy.host' => 'server.postgres.database.azure.com'}
    render = ->(extra) { YAML.safe_load(RenderContext.new('azure-postgres-auth-proxy', props.merge(extra)).render('azure-postgres-auth-proxy', 'bpm.yml.erb'))['processes'].first }
    process = render.call({})
    assert_includes process['args'], '-listen-addr=127.0.0.1:5432'
    assert_equal 'ManagedIdentityCredential', process['env']['AZURE_TOKEN_CREDENTIALS']
    assert_equal 'system', process['env']['PGSSLROOTCERT']
    assert_equal '/var/vcap/packages/ca-certificates/certs/ca-certificates.crt', process['env']['SSL_CERT_FILE']
    refute process['env'].key?('AZURE_CLIENT_ID')
    custom = render.call({'azure_postgres_auth_proxy.client_id' => 'pg-client-id', 'azure_postgres_auth_proxy.ca_cert' => 'pem'})
    assert_equal 'pg-client-id', custom['env']['AZURE_CLIENT_ID']
    assert_equal '/var/vcap/jobs/azure-postgres-auth-proxy/config/ca.crt', custom['env']['SSL_CERT_FILE']
    assert_raises(RuntimeError) { render.call({'azure_postgres_auth_proxy.port' => 0}) }
    assert_raises(RuntimeError) { render.call({'azure_postgres_auth_proxy.host' => '127.0.0.1'}) }
  end

  def test_initialization_only_runs_in_bootstrap_launcher
    props = {'juicefs.volume.initialize' => true}
    bootstrap = RenderContext.new('juicefs-volume', props)
    assert_includes bootstrap.render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
    refute_includes bootstrap.render('juicefs-volume', 'pre-start.erb'), 'juicefs-launcher format'
    refute_includes RenderContext.new('juicefs-volume', props, {}, false).render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
    refute_includes RenderContext.new('juicefs-volume').render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
  end

  def mount_script(props = {}, bootstrap = true)
    RenderContext.new('juicefs-volume', props, {}, bootstrap).render('juicefs-volume', 'mount.erb')
  end

  def syntax_ok?(script)
    _out, _err, status = Open3.capture3('bash', '-n', stdin_data: script)
    status.success?
  end

  def test_mount_script_initializes_with_retries_before_it_execs_the_mount
    script = mount_script('juicefs.volume.initialize' => true)
    assert syntax_ok?(script), 'bootstrap mount script is not valid bash'
    format_call = %r{/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher format \\\n\s+/var/vcap/jobs/juicefs-volume/config/config.json}
    mount_call = 'exec /var/vcap/packages/juicefs-launcher/bin/juicefs-launcher mount /var/vcap/jobs/juicefs-volume/config/config.json'
    assert_includes script, 'set -euo pipefail'
    assert_includes script, 'for attempt in {1..60}'
    assert_includes script, 'sleep 5'
    assert_includes script, 'initialize.stderr.log'
    assert_includes script, 'exit 1'
    assert script =~ format_call, 'format call missing'
    assert script.index(mount_call), 'mount exec missing'
    assert_operator script =~ format_call, :<, script.index(mount_call)
    assert_equal 1, script.scan(mount_call).size
  end

  def test_mount_script_only_mounts_when_it_does_not_initialize
    [[{}, true], [{'juicefs.volume.initialize' => true}, false], [{'juicefs.volume.initialize' => false}, true]].each do |props, bootstrap|
      script = mount_script(props, bootstrap)
      assert syntax_ok?(script), "mount script is not valid bash for #{props} bootstrap=#{bootstrap}"
      refute_includes script, 'juicefs-launcher format'
      refute_includes script, 'for attempt'
      assert_includes script, 'exec /var/vcap/packages/juicefs-launcher/bin/juicefs-launcher mount /var/vcap/jobs/juicefs-volume/config/config.json'
    end
  end
end

# Renders the volume settings of the mounter and of the format errand.
module VolumeSettingsRendering
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_volume(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def render_format(properties = {})
    database = FakeLink.new({'databases.port' => 5432, 'databases.roles' => [{'name' => 'juicefs', 'password' => 'secret'}]})
    database.instances.first.address = '10.0.0.4'
    blobstore = FakeLink.new({'blobstore.hostname' => 'blobstore.internal', 'blobstore.port' => 4443, 'blobstore.admin_users' => [{'username' => 'juicefs', 'password' => 'secret'}]})
    links = {'postgres' => database, 'blobstore' => blobstore}
    JSON.parse(RenderContext.new('format-volume', properties, links).render('format-volume', 'config.json.erb'))['volume']
  end
end

class TrashAndCompressionTemplatesTest < Minitest::Test
  include VolumeSettingsRendering

  def test_trash_is_off_and_new_filesystems_use_lz4_by_default
    [render_volume, render_format].each do |volume|
      assert_equal 0, volume['trashDays']
      assert_equal 'lz4', volume['compression']
    end
  end

  def test_mounter_and_format_errand_render_configured_settings
    props = {'juicefs.volume.trash_days' => 7, 'juicefs.volume.compression' => 'zstd'}
    [render_volume(props), render_format(props)].each do |volume|
      assert_equal 7, volume['trashDays']
      assert_equal 'zstd', volume['compression']
    end
    assert_equal 36500, render_volume('juicefs.volume.trash_days' => 36500)['trashDays']
    assert_equal 'none', render_format('juicefs.volume.compression' => 'none')['compression']
  end

  def test_rejects_trash_days_and_compression_the_launcher_cannot_pass_to_juicefs
    [-1, 36501, '7', 1.5, true].each do |days|
      assert_raises(RuntimeError, "trash_days #{days.inspect}") { render_volume('juicefs.volume.trash_days' => days) }
      assert_raises(RuntimeError, "trash_days #{days.inspect}") { render_format('juicefs.volume.trash_days' => days) }
    end
    ['gzip', 'LZ4', '', 4].each do |compression|
      assert_raises(RuntimeError, "compression #{compression.inspect}") { render_volume('juicefs.volume.compression' => compression) }
      assert_raises(RuntimeError, "compression #{compression.inspect}") { render_format('juicefs.volume.compression' => compression) }
    end
  end
end

class FormatSettingsTemplatesTest < Minitest::Test
  include VolumeSettingsRendering

  def test_new_filesystems_use_the_juicefs_block_size_and_no_hash_prefix_by_default
    [render_volume, render_format].each do |volume|
      assert_equal 4096, volume['blockSizeKiB']
      assert_equal false, volume['hashPrefix']
    end
  end

  def test_mounter_and_format_errand_render_block_size_and_hash_prefix
    props = {'juicefs.volume.block_size_kib' => 1024, 'juicefs.volume.hash_prefix' => true}
    [render_volume(props), render_format(props)].each do |volume|
      assert_equal 1024, volume['blockSizeKiB']
      assert_equal true, volume['hashPrefix']
    end
    assert_equal 64, render_volume('juicefs.volume.block_size_kib' => 64)['blockSizeKiB']
    assert_equal 16384, render_format('juicefs.volume.block_size_kib' => 16384)['blockSizeKiB']
  end

  def test_rejects_block_sizes_juicefs_would_round_and_hash_prefixes_that_are_not_booleans
    [0, 32, 1000, 32768, -4096, '4096', 4096.0].each do |size|
      assert_raises(RuntimeError, "block_size_kib #{size.inspect}") { render_volume('juicefs.volume.block_size_kib' => size) }
      assert_raises(RuntimeError, "block_size_kib #{size.inspect}") { render_format('juicefs.volume.block_size_kib' => size) }
    end
    ['true', 1, ''].each do |prefix|
      assert_raises(RuntimeError, "hash_prefix #{prefix.inspect}") { render_volume('juicefs.volume.hash_prefix' => prefix) }
      assert_raises(RuntimeError, "hash_prefix #{prefix.inspect}") { render_format('juicefs.volume.hash_prefix' => prefix) }
    end
  end
end

class QuotaTemplatesTest < Minitest::Test
  include VolumeSettingsRendering

  def test_quotas_are_left_to_juicefs_unless_they_are_set
    [render_volume, render_format].each do |volume|
      refute volume.key?('capacityGiB')
      refute volume.key?('inodes')
    end
  end

  def test_mounter_and_format_errand_render_configured_quotas
    props = {'juicefs.volume.capacity_gib' => 100, 'juicefs.volume.inodes' => 1000000}
    [render_volume(props), render_format(props)].each do |volume|
      assert_equal 100, volume['capacityGiB']
      assert_equal 1000000, volume['inodes']
    end
    zero = {'juicefs.volume.capacity_gib' => 0, 'juicefs.volume.inodes' => 0}
    assert_equal({'capacityGiB' => 0, 'inodes' => 0}, render_volume(zero).slice('capacityGiB', 'inodes'))
    assert_equal 8589934591, render_format('juicefs.volume.capacity_gib' => 8589934591)['capacityGiB']
  end

  def test_rejects_quotas_the_launcher_cannot_pass_to_juicefs
    [-1, 8589934592, '100', 1.5, true].each do |capacity|
      assert_raises(RuntimeError, "capacity_gib #{capacity.inspect}") { render_volume('juicefs.volume.capacity_gib' => capacity) }
      assert_raises(RuntimeError, "capacity_gib #{capacity.inspect}") { render_format('juicefs.volume.capacity_gib' => capacity) }
    end
    [-1, '100', 1.5, false].each do |inodes|
      assert_raises(RuntimeError, "inodes #{inodes.inspect}") { render_volume('juicefs.volume.inodes' => inodes) }
      assert_raises(RuntimeError, "inodes #{inodes.inspect}") { render_format('juicefs.volume.inodes' => inodes) }
    end
  end
end

class EncryptionTemplatesTest < Minitest::Test
  include VolumeSettingsRendering

  KEY = "-----BEGIN PRIVATE KEY-----\nTUlJRWZha2U=\n-----END PRIVATE KEY-----\n"
  ENCRYPTED_KEYS = [
    "-----BEGIN ENCRYPTED PRIVATE KEY-----\nTUlJRWZha2U=\n-----END ENCRYPTED PRIVATE KEY-----\n",
    "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-256-CBC,00\n\nTUlJRWZha2U=\n-----END RSA PRIVATE KEY-----\n"
  ]

  def render_job(job, properties = {}, links = {})
    context = if job == 'format-volume'
      database = FakeLink.new({'databases.port' => 5432, 'databases.roles' => [{'name' => 'juicefs', 'password' => 'secret'}]})
      database.instances.first.address = '10.0.0.4'
      blobstore = FakeLink.new({'blobstore.hostname' => 'blobstore.internal', 'blobstore.port' => 4443, 'blobstore.admin_users' => [{'username' => 'juicefs', 'password' => 'secret'}]})
      RenderContext.new(job, properties, {'postgres' => database, 'blobstore' => blobstore})
    else
      props = links.key?('juicefs_volume') ? properties : {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
      RenderContext.new(job, props, links)
    end
    [JSON.parse(context.render(job, 'config.json.erb')), context.render(job, 'encryption-rsa-key.pem.erb')]
  end

  def provider_link(properties = {})
    FakeLink.new({'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE, 'juicefs.volume.name' => 'volume'}.merge(properties))
  end

  def render_driver(link)
    JSON.parse(RenderContext.new('juicefs-volume-driver', {}, {'juicefs_volume' => link}).render('juicefs-volume-driver', 'config.json.erb'))
  end

  def test_filesystems_are_not_encrypted_by_default
    %w[juicefs-volume format-volume].each do |job|
      config, key = render_job(job)
      refute config.key?('encryption'), job
      assert_equal '', key
    end
    refute render_driver(provider_link).key?('encryption')
  end

  def test_format_jobs_render_the_key_to_a_file_and_name_it_in_the_config
    props = {'juicefs.encryption.rsa_key' => KEY, 'juicefs.encryption.passphrase' => 'rsa-passphrase'}
    %w[juicefs-volume format-volume].each do |job|
      config, key = render_job(job, props)
      assert_equal KEY, key
      assert_equal({'rsaKeyFile' => "/var/vcap/jobs/#{job}/config/encryption-rsa-key.pem", 'algo' => 'aes256gcm-rsa', 'passphrase' => 'rsa-passphrase'}, config['encryption'])
      refute_includes JSON.generate(config), 'TUlJRWZha2U='
    end
    config, = render_job('format-volume', props.merge('juicefs.encryption.algo' => 'chacha20-rsa'))
    assert_equal 'chacha20-rsa', config['encryption']['algo']
  end

  def test_an_unencrypted_key_needs_no_passphrase
    config, = render_job('juicefs-volume', 'juicefs.encryption.rsa_key' => KEY)
    assert_equal({'rsaKeyFile' => '/var/vcap/jobs/juicefs-volume/config/encryption-rsa-key.pem', 'algo' => 'aes256gcm-rsa'}, config['encryption'])
  end

  def test_a_mounter_with_only_a_passphrase_can_mount_an_encrypted_filesystem
    config, key = render_job('juicefs-volume', 'juicefs.encryption.passphrase' => 'rsa-passphrase')
    assert_equal({'passphrase' => 'rsa-passphrase'}, config['encryption'])
    assert_equal '', key
  end

  def test_linked_mounters_and_drivers_take_the_passphrase_from_the_provider
    link = provider_link('juicefs.encryption.passphrase' => 'rsa-passphrase')
    config, = render_job('juicefs-volume', {}, {'juicefs_volume' => link})
    assert_equal({'passphrase' => 'rsa-passphrase'}, config['encryption'])
    assert_equal({'passphrase' => 'rsa-passphrase'}, render_driver(link)['encryption'])
    assert_raises(RuntimeError) { render_job('juicefs-volume', {'juicefs.encryption.passphrase' => 'other'}, {'juicefs_volume' => link}) }
  end

  def test_rejects_settings_juicefs_cannot_use_without_printing_them
    ['not a key', "-----BEGIN CERTIFICATE-----\nTUlJRWZha2U=\n-----END CERTIFICATE-----\n", 1].each do |key|
      %w[juicefs-volume format-volume].each do |job|
        error = assert_raises(RuntimeError, "#{job} rsa_key #{key.inspect}") { render_job(job, 'juicefs.encryption.rsa_key' => key) }
        refute_includes error.message, 'TUlJRWZha2U='
      end
    end
    ENCRYPTED_KEYS.each do |key|
      %w[juicefs-volume format-volume].each do |job|
        error = assert_raises(RuntimeError, job) { render_job(job, 'juicefs.encryption.rsa_key' => key) }
        refute_includes error.message, 'TUlJRWZha2U='
        config, = render_job(job, 'juicefs.encryption.rsa_key' => key, 'juicefs.encryption.passphrase' => 'rsa-passphrase')
        assert_equal 'rsa-passphrase', config['encryption']['passphrase']
      end
    end
    ['aes128', '', 1].each do |algo|
      %w[juicefs-volume format-volume].each do |job|
        assert_raises(RuntimeError, "#{job} algo #{algo.inspect}") { render_job(job, 'juicefs.encryption.rsa_key' => KEY, 'juicefs.encryption.algo' => algo) }
      end
    end
    [1, true].each do |passphrase|
      %w[juicefs-volume format-volume].each do |job|
        assert_raises(RuntimeError, "#{job} passphrase #{passphrase.inspect}") { render_job(job, 'juicefs.encryption.passphrase' => passphrase) }
      end
    end
  end
end

class BandwidthLimitTemplatesTest < Minitest::Test
  include VolumeSettingsRendering

  def test_limits_are_left_to_juicefs_unless_they_are_set
    [render_volume, render_format].each do |volume|
      refute volume.key?('uploadLimitMbps')
      refute volume.key?('downloadLimitMbps')
    end
  end

  def test_mounter_and_format_errand_render_configured_limits
    props = {'juicefs.volume.upload_limit_mbps' => 100, 'juicefs.volume.download_limit_mbps' => 0}
    [render_volume(props), render_format(props)].each do |volume|
      assert_equal 100, volume['uploadLimitMbps']
      assert_equal 0, volume['downloadLimitMbps']
    end
  end

  def test_rejects_limits_that_are_not_non_negative_integers
    [-1, '100', 1.5, true].each do |limit|
      %w[upload download].each do |direction|
        name = "juicefs.volume.#{direction}_limit_mbps"
        assert_raises(RuntimeError, "#{name} #{limit.inspect}") { render_volume(name => limit) }
        assert_raises(RuntimeError, "#{name} #{limit.inspect}") { render_format(name => limit) }
      end
    end
  end
end

class BackgroundJobsTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_mounter(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def render_driver(properties = {})
    volume = FakeLink.new({'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE, 'juicefs.volume.name' => 'volume'})
    JSON.parse(RenderContext.new('juicefs-volume-driver', properties, {'juicefs_volume' => volume}).render('juicefs-volume-driver', 'config.json.erb'))['volume']
  end

  def test_the_broker_mount_owns_background_jobs_and_cell_mounts_do_not
    assert_equal false, render_mounter['noBGJob']
    assert_equal true, render_driver['noBGJob']
  end

  def test_each_mount_can_be_switched
    assert_equal true, render_mounter('juicefs.volume.background_jobs' => false)['noBGJob']
    assert_equal false, render_driver('juicefs.driver.background_jobs' => true)['noBGJob']
  end

  def test_nil_properties_fall_back_to_the_spec_defaults_like_bosh
    volume = render_mounter('juicefs.volume.trash_days' => nil, 'juicefs.volume.compression' => nil, 'juicefs.volume.background_jobs' => nil)
    assert_equal 0, volume['trashDays']
    assert_equal 'lz4', volume['compression']
    assert_equal false, volume['noBGJob']
    assert_equal true, render_driver('juicefs.driver.background_jobs' => nil)['noBGJob']
  end

  def test_rejects_values_that_are_not_booleans
    ['true', 'false', 1, 0, ''].each do |value|
      assert_raises(RuntimeError, "volume #{value.inspect}") { render_mounter('juicefs.volume.background_jobs' => value) }
      assert_raises(RuntimeError, "driver #{value.inspect}") { render_driver('juicefs.driver.background_jobs' => value) }
    end
  end
end

class MetadataBackupTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_mounter(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def test_backups_are_off_by_default
    assert_equal 0, render_mounter['backupMeta']
    assert_equal 0, render_mounter('juicefs.volume.backup_meta' => nil)['backupMeta']
  end

  def test_passes_the_interval_in_seconds
    assert_equal 3600, render_mounter('juicefs.volume.backup_meta' => 3600)['backupMeta']
    assert_equal 300, render_mounter('juicefs.volume.backup_meta' => 300)['backupMeta']
  end

  def test_rejects_intervals_the_launcher_cannot_pass_to_juicefs
    [-1, 299, 31_536_001, '3600', 1.5, true].each do |seconds|
      assert_raises(RuntimeError, "backup_meta #{seconds.inspect}") { render_mounter('juicefs.volume.backup_meta' => seconds) }
    end
  end
end

class MetricsAddressTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_mounter(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def test_the_address_is_empty_by_default
    assert_equal '', render_mounter['metricsAddress']
    assert_equal '', render_mounter('juicefs.volume.metrics_address' => nil)['metricsAddress']
  end

  def test_passes_the_configured_address
    assert_equal '127.0.0.1:9569', render_mounter('juicefs.volume.metrics_address' => '127.0.0.1:9569')['metricsAddress']
  end

  def test_rejects_values_that_are_not_host_and_port
    [9569, true, '127.0.0.1', '127.0.0.1:metrics', '127.0.0.1:0', '127.0.0.1:65536', '--no-bgjob'].each do |address|
      assert_raises(RuntimeError, "metrics_address #{address.inspect}") { render_mounter('juicefs.volume.metrics_address' => address) }
    end
  end

  def test_the_volume_driver_has_no_metrics_address
    spec = YAML.safe_load(File.read(File.join(__dir__, '..', 'jobs', 'juicefs-volume-driver', 'spec')))
    refute spec['properties'].key?('juicefs.volume.metrics_address')
    refute spec['properties'].key?('juicefs.driver.metrics_address')
  end
end

class BrokerControlScriptTest < Minitest::Test
  # Renders ctl for the broker and runs it against stand-ins for findmnt, setsid,
  # and the broker binary, with every path redirected into a temporary directory.
  def sandbox(dir, mount_point:, timeout: nil, mounted: true)
    props = {'juicefs.broker.password' => 'pw'}
    props['juicefs.broker.mount_ready_timeout'] = timeout if timeout
    link = FakeLink.new({'juicefs.volume.mount_point' => mount_point})
    ctl = RenderContext.new('juicefs-broker', props, {'juicefs_mount' => link}).render('juicefs-broker', 'ctl.erb')
    ctl = ctl.gsub('/var/vcap/sys/run', "#{dir}/run").gsub('/var/vcap/sys/log', "#{dir}/log").gsub('/var/vcap/packages/cf-volume-broker/bin', "#{dir}/bin")
    FileUtils.mkdir_p(["#{dir}/bin", "#{dir}/stubs"])
    File.write("#{dir}/bin/cf-volume-broker", "#!/bin/sh\nexec sleep 30\n")
    File.write("#{dir}/stubs/findmnt", "#!/bin/sh\necho \"$*\" >> #{dir}/findmnt.calls\n#{mounted ? 'echo fuse.juicefs' : 'exit 0'}\n")
    File.write("#{dir}/stubs/setsid", "#!/bin/sh\nexec \"$@\"\n")
    File.write("#{dir}/ctl", ctl)
    FileUtils.chmod(0o755, ["#{dir}/bin/cf-volume-broker", "#{dir}/stubs/findmnt", "#{dir}/stubs/setsid", "#{dir}/ctl"])
    {'PATH' => "#{dir}/stubs:#{ENV['PATH']}"}
  end

  def wait_until(seconds = 10)
    deadline = Time.now + seconds
    sleep 0.1 until yield || Time.now > deadline
    assert yield
  end

  def alive?(pid)
    system('kill', '-0', pid, err: File::NULL)
  end

  def test_rendered_script_is_valid_bash
    Dir.mktmpdir do |dir|
      sandbox(dir, mount_point: '/mnt/juicefs')
      _out, err, status = Open3.capture3('bash', '-n', "#{dir}/ctl")
      assert status.success?, err
    end
  end

  def test_start_returns_at_once_and_the_pidfile_holds_the_broker
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs')
      started = Time.now
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'start')
      assert status.success?, err
      assert_operator Time.now - started, :<, 3
      pidfile = "#{dir}/run/juicefs-broker/juicefs-broker.pid"
      wait_until { File.exist?(pidfile) && File.read(pidfile).strip =~ /\A\d+\z/ }
      pid = File.read(pidfile).strip
      assert alive?(pid), 'the pidfile pid is not running'
      wait_until { File.exist?("/proc/#{pid}/cmdline") ? File.read("/proc/#{pid}/cmdline").include?('sleep') : true }
      _out, err, stopped = Open3.capture3(env, "#{dir}/ctl", 'stop')
      assert stopped.success?, err
      wait_until { !alive?(pid) }
    end
  end

  def test_start_returns_at_once_when_the_mount_is_missing_and_the_broker_gives_up
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs', timeout: 1, mounted: false)
      started = Time.now
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'start')
      assert status.success?, err
      assert_operator Time.now - started, :<, 3
      log = "#{dir}/log/juicefs-broker/broker.stderr.log"
      wait_until { File.exist?(log) && File.read(log).include?('JuiceFS root is not mounted') }
      wait_until { !File.exist?("#{dir}/run/juicefs-broker/juicefs-broker.pid") }
    end
  end

  def test_wait_lasts_for_the_configured_timeout
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs', timeout: 1, mounted: false)
      Open3.capture3(env, "#{dir}/ctl", 'start')
      wait_until { !File.exist?("#{dir}/run/juicefs-broker/juicefs-broker.pid") }
      # One check per tenth of a second for the timeout, then a final check.
      assert_equal 11, File.read("#{dir}/findmnt.calls").lines.size
    end
  end

  def test_mount_point_reaches_findmnt_unchanged
    Dir.mktmpdir do |dir|
      mount_point = "#{dir}/mount point$x\"'`id`"
      env = sandbox(dir, mount_point: mount_point)
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'start')
      assert status.success?, err
      wait_until { File.exist?("#{dir}/findmnt.calls") }
      assert_equal "-rn -o FSTYPE --target #{mount_point}\n", File.read("#{dir}/findmnt.calls").lines.first
      Open3.capture3(env, "#{dir}/ctl", 'stop')
    end
  end

  def test_ctl_does_not_accept_other_commands
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs')
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'restart')
      assert_equal 2, status.exitstatus
      assert_includes err, 'Usage: ctl {start|stop}'
    end
  end
end

class MountDnsWaitTest < Minitest::Test
  POSTGRES = {'type' => 'postgres', 'host' => 'sql-db.service.cf.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}

  def render(properties = {}, links = {}, bootstrap = true)
    props = {'juicefs.volume.initialize' => true, 'juicefs.metadata' => POSTGRES}.merge(properties)
    RenderContext.new('juicefs-volume', props, links, bootstrap).render('juicefs-volume', 'mount.erb')
  end

  def valid_bash?(script)
    _out, _err, status = Open3.capture3('bash', '-n', stdin_data: script)
    status.success?
  end

  # Runs the script with every path redirected into dir. getent resolves the
  # host on the call numbered resolves_on, or never when that is nil.
  def run_script(script, dir, resolves_on: nil)
    bin = "#{dir}/bin"
    FileUtils.mkdir_p(["#{bin}", "#{dir}/log"])
    File.write("#{bin}/getent", "#!/bin/bash\nprintf '%s\\n' \"$2\" >> #{dir}/getent.args\n#{resolves_on ? "[ $(wc -l < #{dir}/getent.args) -ge #{resolves_on} ]" : 'false'}\n")
    File.write("#{bin}/sleep", "#!/bin/bash\nexit 0\n")
    File.write("#{bin}/install", "#!/bin/bash\nexit 0\n")
    File.write("#{bin}/juicefs-launcher", "#!/bin/bash\necho \"$1\" >> #{dir}/launcher.calls\nexit 0\n")
    FileUtils.chmod(0o755, Dir["#{bin}/*"])
    path = script.gsub('/var/vcap/sys/log/juicefs-volume', "#{dir}/log").gsub('/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher', "#{bin}/juicefs-launcher")
    File.write("#{dir}/run.sh", path)
    _out, err, status = Open3.capture3({'PATH' => "#{bin}:#{ENV['PATH']}"}, 'bash', "#{dir}/run.sh")
    assert status.success?, err
  end

  def read(dir, name)
    File.exist?("#{dir}/#{name}") ? File.read("#{dir}/#{name}") : ''
  end

  def test_waits_for_the_metadata_host_to_resolve_before_the_first_format
    script = render
    assert valid_bash?(script)
    assert_includes script, 'getent hosts "$META_HOST"'
    assert_operator script.index('getent hosts'), :<, script.index('juicefs-launcher format')
    Dir.mktmpdir do |dir|
      run_script(script, dir, resolves_on: 3)
      assert_equal ['sql-db.service.cf.internal'] * 3, read(dir, 'getent.args').split("\n")
      assert_equal %w[format mount], read(dir, 'launcher.calls').split
      refute_includes read(dir, 'log/initialize.stderr.log'), 'trying format anyway'
    end
  end

  def test_formats_anyway_when_the_host_never_resolves
    Dir.mktmpdir do |dir|
      run_script(render, dir)
      assert_equal 30, read(dir, 'getent.args').split("\n").size
      assert_equal %w[format mount], read(dir, 'launcher.calls').split
      assert_includes read(dir, 'log/initialize.stderr.log'), 'sql-db.service.cf.internal did not resolve within 60 seconds; trying format anyway'
    end
  end

  def test_quotes_the_metadata_host
    host = 'a"b$(id)`x`.example'
    script = render('juicefs.metadata' => POSTGRES.merge('host' => host))
    assert valid_bash?(script)
    assert_includes script, "META_HOST=#{Shellwords.escape(host)}\n"
    refute_includes script, "getent hosts #{host}"
    Dir.mktmpdir do |dir|
      run_script(script, dir)
      assert_equal [host], read(dir, 'getent.args').split("\n").uniq
    end
  end

  def test_reads_the_host_from_the_linked_mounter_on_a_consumer
    link = FakeLink.new({'juicefs.metadata' => POSTGRES.merge('host' => 'linked.example')})
    assert_includes render({'juicefs.metadata' => {}}, {'juicefs_volume' => link}), "META_HOST=linked.example\n"
  end

  def test_skips_the_wait_when_there_is_no_name_to_resolve
    {
      'IPv4 literal' => render('juicefs.metadata' => POSTGRES.merge('host' => '10.0.0.5')),
      'IPv6 literal' => render('juicefs.metadata' => POSTGRES.merge('host' => 'fd00::5')),
      'no host' => render('juicefs.metadata' => {'type' => 'postgres'}),
      'local Azure proxy' => render({}, {'azure_postgres_proxy' => FakeLink.new({'azure_postgres_auth_proxy.port' => 15432})}),
      'not the bootstrap instance' => render({}, {}, false),
      'initialization off' => render('juicefs.volume.initialize' => false)
    }.each do |name, script|
      assert valid_bash?(script), name
      refute_includes script, 'getent', name
    end
  end
end

class VolumeDriverTemplatesTest < Minitest::Test
  def driver_ctl(props = {})
    RenderContext.new('juicefs-volume-driver', props).render('juicefs-volume-driver', 'ctl.erb')
  end

  def test_driver_listens_on_the_default_loopback_port
    ctl = driver_ctl
    assert ctl.start_with?("#!/usr/bin/env bash\n"), 'shebang must be the first line'
    assert_includes ctl, 'export JUICEFS_DRIVER_ADDR="127.0.0.1:7591"'
  end

  def test_driver_listens_on_the_configured_port
    assert_includes driver_ctl('juicefs.driver.listen_port' => 7600), 'export JUICEFS_DRIVER_ADDR="127.0.0.1:7600"'
  end

  def test_driver_rejects_ports_outside_the_tcp_range
    [0, 65536, -1, '7591', 7591.5, '7591"; id; "'].each do |port|
      assert_raises(RuntimeError, "listen_port #{port.inspect}") { driver_ctl('juicefs.driver.listen_port' => port) }
    end
  end

  def test_driver_keeps_unused_caches_for_a_week_by_default
    assert_includes driver_ctl, 'export JUICEFS_DRIVER_CACHE_RETENTION_HOURS="168"'
  end

  def test_driver_passes_the_configured_cache_retention
    assert_includes driver_ctl('juicefs.driver.cache_retention_hours' => 24), 'export JUICEFS_DRIVER_CACHE_RETENTION_HOURS="24"'
    assert_includes driver_ctl('juicefs.driver.cache_retention_hours' => 87600), 'export JUICEFS_DRIVER_CACHE_RETENTION_HOURS="87600"'
  end

  def test_driver_rejects_a_cache_retention_that_is_not_a_whole_number_of_hours
    [0, -1, 87601, 1.5, '24', true, '24"; id; "'].each do |hours|
      assert_raises(RuntimeError, "cache_retention_hours #{hours.inspect}") { driver_ctl('juicefs.driver.cache_retention_hours' => hours) }
    end
  end

  def driver_monit(props = {})
    RenderContext.new('juicefs-volume-driver', props).render_monit('juicefs-volume-driver')
  end

  # JuiceFS waits 30 seconds after TERM before its final flush, so the driver
  # waits two minutes by default before it kills a mount client.
  def test_driver_gives_each_mount_client_two_minutes_to_flush_and_exit_by_default
    assert_includes driver_ctl, 'export JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS="120"'
    assert_includes driver_ctl('juicefs.driver.stop_timeout' => nil), 'export JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS="120"'
  end

  def test_driver_passes_the_configured_stop_timeout
    assert_includes driver_ctl('juicefs.driver.stop_timeout' => 60), 'export JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS="60"'
    assert_includes driver_ctl('juicefs.driver.stop_timeout' => 240), 'export JUICEFS_DRIVER_STOP_TIMEOUT_SECONDS="240"'
  end

  def test_driver_stop_timeout_leaves_room_for_the_flush_and_fits_the_agent_stop_window
    [30, 59, 241, 0, -1, 90.5, '120', true, '120"; id; "'].each do |value|
      assert_raises(RuntimeError, "stop_timeout #{value.inspect}") { driver_ctl('juicefs.driver.stop_timeout' => value) }
    end
  end

  # A stop gives in-flight requests up to 30 seconds, then gives every mount
  # client the stop timeout at once, so monit waits for both and 15 seconds
  # more, which still fits the five minutes the BOSH agent waits.
  def test_monit_stop_timeout_covers_the_request_drain_and_the_client_stop_timeout
    assert_includes driver_monit, 'stop program "/var/vcap/jobs/juicefs-volume-driver/bin/ctl stop" with timeout 165 seconds'
    assert_includes driver_monit('juicefs.driver.stop_timeout' => 240), 'with timeout 285 seconds'
    assert_includes driver_monit('juicefs.driver.stop_timeout' => 60), 'with timeout 105 seconds'
  end

  def test_drain_returns_at_once_so_it_never_shortens_the_stop
    drain = RenderContext.new('juicefs-volume-driver').render('juicefs-volume-driver', 'drain.erb')
    assert_equal "0\n", Open3.capture2('bash', stdin_data: drain).first
  end
end

class BrokerStartTimeoutTest < Minitest::Test
  def test_monit_allows_the_start_program_ninety_seconds
    monit = File.read(File.join(ROOT, 'jobs', 'juicefs-broker', 'monit'))
    assert_match(%r{start program "/var/vcap/jobs/juicefs-broker/bin/ctl start" with timeout 90 seconds$}, monit)
  end

  def test_default_mount_wait_stays_below_the_monit_start_timeout
    spec = YAML.load_file(File.join(ROOT, 'jobs', 'juicefs-broker', 'spec'))
    property = spec.fetch('properties').fetch('juicefs.broker.mount_ready_timeout')
    assert_equal 80, property['default']
    assert_operator property['default'], :<, 90
    assert_includes property['description'], '90 second start timeout in the monit file'
  end
end
